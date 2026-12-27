// 本文件实现命令审批门（对应 Hermes Agent 的 tools/approval*.py）。
//
// 职责拆分（与 Hermes 对齐）：
//
//  1. 风险分级：把一条 shell 命令字符串归类为 Safe / NeedsApproval / Dangerous / Blocked，
//     其中 Blocked 是不可绕过的硬线（即使 Yolo 也拒绝），Dangerous/NeedsApproval 走审批；
//  2. 审批模式：Ask（默认，等人）/ Yolo（本会话自动放行非 Blocked）/ Allowlist（只放行
//     永久允许条目）/ Deny（自动拒绝非 Safe）；
//  3. 拒绝熔断：连续 N 次被拒后本会话进入 Deny 模式（带原因），冷却结束或显式重置后恢复；
//  4. 永久允许列表：按（首 token + 命令哈希）签名持久化到 <instance>/data/approval_state.json；
//  5. 待审批队列：Submit/Resolve/Wait/ListPending，供聊天式审批人（“允许/拒绝”）使用；
//  6. 审计：每次判定写入审批审计列表，并镜像到 Policy 审计（WebUI 可查）。
//
// 与 authz.Check 的分工：
//
//	authz.Check     = “这个主体能不能用这个工具”（身份 / 工具级别）
//	审批门           = “这条具体命令是否安全”（命令内容）
package authz

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"golang.org/x/text/unicode/norm"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/paths"
)

// ---------------------------------------------------------------------------
// 风险分级
// ---------------------------------------------------------------------------

// RiskLevel 是命令风险级别。数值越大越危险。
type RiskLevel int

// 风险级别常量。
const (
	RiskSafe          RiskLevel = iota // 明显安全（查询、只读、开发工具）
	RiskNeedsApproval                  // 有副作用但可恢复（工作目录内写、包安装、git push）
	RiskDangerous                      // 破坏性/提权/外传/持久化/越界写（需人工或守卫模型批准）
	RiskBlocked                        // 硬线：任何模式（含 Yolo）都禁止
)

// String 返回风险级别名（配置/审计/WebUI 通用）。
func (r RiskLevel) String() string {
	switch r {
	case RiskBlocked:
		return "blocked"
	case RiskDangerous:
		return "dangerous"
	case RiskNeedsApproval:
		return "needs_approval"
	default:
		return "safe"
	}
}

// CommandRisk 是一条命令的分类结果。
type CommandRisk struct {
	Level   RiskLevel `json:"level"`
	Reasons []string  `json:"reasons,omitempty"`
}

// splitTokens 与 internal/computer 的 splitCommand 分词逻辑保持一致。
//
// 这里复制而非导入：computer 包依赖 authz（审批门类型），authz 反向导入会成环；
// 分词规则本身很短，复制是任务允许且更安全的做法。
func splitTokens(command string) ([]string, error) {
	var tokens []string
	var current strings.Builder
	inToken := false
	var quote rune
	for _, r := range command {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				current.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
			inToken = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if inToken {
				tokens = append(tokens, current.String())
				current.Reset()
				inToken = false
			}
		default:
			current.WriteRune(r)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("命令引号未闭合")
	}
	if inToken {
		tokens = append(tokens, current.String())
	}
	return tokens, nil
}

// markCommandStarts 把引号外的命令分隔符（; && || | 单个 & 与换行）
// 归一成换行，用于“命令位置”锚定，避免引号内文本被误当命令。
//
// ⚠️ **双引号里的 `$(...)` / 反引号会被重新扫描** ✓ ——
// 它们是**可执行的** ✗ ⇒ 里面的换行**保留为命令边界** ✓✓
// （见 `quote_scan.go` ✓ —— 口径照抄 Hermes `tools/approval_detection.py:1253-1272` ✓）。
func markCommandStarts(command string) string {
	marked, _ := scanCommandVariants(command, 0)
	return marked
}

// maskQuotedProse 把引号内的字面量替换成空格（保留引号本身），
// 用于“无命令词”的规则（fork bomb、重定向到块设备）不对引用文本误判。
//
// ⚠️ **单引号里的一切都是数据** ✓ ⇒ 完全遮蔽 ✓✓；
// ⚠️ **双引号里的 `$(...)` / 反引号是「可执行的」** ✗ ⇒ **不遮蔽** ✓
// （见 `quote_scan.go` ✓ —— 口径照抄 Hermes `tools/approval_detection.py:1253-1272` ✓）。
func maskQuotedProse(command string) string {
	_, masked := scanCommandVariants(command, 0)
	return masked
}

// commandName 返回命令词（去路径、小写、去 .exe 后缀）。
func commandName(token string) string {
	if idx := strings.LastIndexAny(token, "/\\"); idx >= 0 {
		token = token[idx+1:]
	}
	name := strings.ToLower(strings.TrimSpace(token))
	return strings.TrimSuffix(name, ".exe")
}

// 需要“递归 + 根/系统目录”组合才判硬线的受保护根路径。
var protectedRoots = map[string]struct{}{
	"/": {}, "/*": {}, "//": {}, "/.": {}, "/..": {}, "/./": {},
	"/etc": {}, "/etc/*": {}, "/usr": {}, "/usr/*": {}, "/var": {}, "/var/*": {},
	"/bin": {}, "/bin/*": {}, "/sbin": {}, "/sbin/*": {}, "/boot": {}, "/boot/*": {},
	"/lib": {}, "/lib/*": {}, "/root": {}, "/root/*": {}, "/home": {}, "/home/*": {},
	"~": {}, "~/": {}, "~/*": {}, "$home": {}, "${home}": {}, "$home/": {},
	"c:": {}, "c:\\": {}, "c:/*": {}, "c:\\*": {},
}

// 破坏性工具：任何 token 位置命中即 Dangerous（与 computer.DefaultDenylist 对齐）。
var dangerousTools = map[string]string{
	"rm":                     "删除文件（rm）",
	"rmdir":                  "删除目录（rmdir）",
	"del":                    "删除文件（del）",
	"erase":                  "删除文件（erase）",
	"rd":                     "删除目录（rd）",
	"remove-item":            "删除项（Remove-Item）",
	"ri":                     "删除项（Remove-Item 别名）",
	"shutdown":               "关机（shutdown）",
	"reboot":                 "重启（reboot）",
	"halt":                   "停机（halt）",
	"poweroff":               "关机（poweroff）",
	"restart-computer":       "重启（Restart-Computer）",
	"stop-computer":          "关机（Stop-Computer）",
	"taskkill":               "强制结束进程（taskkill）",
	"kill":                   "结束进程（kill）",
	"pkill":                  "按名结束进程（pkill）",
	"killall":                "按名结束进程（killall）",
	"stop-process":           "结束进程（Stop-Process）",
	"vssadmin":               "卷影副本管理（vssadmin）",
	"wbadmin":                "备份管理（wbadmin）",
	"cipher":                 "擦除空闲空间（cipher）",
	"diskpart":               "磁盘分区（diskpart）",
	"format":                 "格式化卷（format）",
	"dd":                     "裸磁盘读写（dd）",
	"takeown":                "夺取文件所有权（takeown）",
	"scp":                    "远程拷贝（scp）",
	"sftp":                   "远程文件传输（sftp）",
	"nc":                     "裸网络连接/反弹 shell（nc）",
	"ncat":                   "裸网络连接/反弹 shell（ncat）",
	"netcat":                 "裸网络连接/反弹 shell（netcat）",
	"socat":                  "网络管道（socat）",
	"ssh":                    "远程执行（ssh）",
	"schtasks":               "计划任务（schtasks）",
	"crontab":                "定时任务（crontab）",
	"new-scheduledtask":      "创建计划任务（New-ScheduledTask）",
	"register-scheduledtask": "注册计划任务（Register-ScheduledTask）",
	"launchctl":              "服务管理（launchctl）",
	"mklabel":                "重写磁盘分区表（parted mklabel）",
}

// 提权工具。
var privilegeEscalationTools = map[string]struct{}{
	"sudo": {}, "su": {}, "runas": {}, "doas": {}, "pkexec": {}, "gsudo": {},
}

// 包管理器（配合安装动作才判 NeedsApproval）。
var packageManagers = map[string]struct{}{
	"pip": {}, "pip3": {}, "npm": {}, "yarn": {}, "pnpm": {}, "bun": {},
	"apt": {}, "apt-get": {}, "aptitude": {}, "dnf": {}, "yum": {}, "zypper": {},
	"pacman": {}, "brew": {}, "choco": {}, "winget": {}, "scoop": {},
	"gem": {}, "cargo": {}, "conda": {}, "uv": {}, "poetry": {},
}

// 安装/卸载类动作词。
var installVerbs = map[string]struct{}{
	"install": {}, "add": {}, "remove": {}, "uninstall": {}, "upgrade": {},
	"update": {}, "purge": {}, "erase": {}, "i": {}, "-s": {}, "--save": {},
}

// 硬线正则表。useMarked=true 表示在“命令位置已归一”（marked）文本上匹配；
// false 表示在引号屏蔽（masked，保留 | > 等原始字符）文本上匹配——
// 管道/重定向规则必须用后者，因为 marked 会把 | 归一成换行。
var hardlineRegexes = []struct {
	re        *regexp.Regexp
	desc      string
	useMarked bool
}{
	{regexp.MustCompile(`(?i)(^|\n)[ \t]*sudo[ \t]+-s\b`), "sudo -S 从标准输入读取密码（提权爆破面）", true},
	{regexp.MustCompile(`(?i)(^|\n)[ \t]*systemctl[ \t]+(poweroff|reboot|halt|kexec)\b`), "systemctl 关机/重启", true},
	{regexp.MustCompile(`(?i)(^|\n)[ \t]*(init|telinit)[ \t]+[06]\b`), "init/telinit 关机或重启", true},
	{regexp.MustCompile(`(?i)>>?[ \t]*/dev/(sd|nvme|hd|mmcblk|vd|xvd)[a-z0-9]*`), "重定向写入裸块设备", false},
	// ⚠️ **任意来源**的内容管道给 shell ⇒ 硬线拒绝 ✓。
	//
	// 为什么改成「任意来源」而不是只拦下载类 ✓：
	// 出厂配置是 `computer.shell = 'powershell'`（`config/bot_config.toml:316` ✓）⇒
	// ⇒ **管道语义默认可达** ✓ ⇒ ⇒ `echo x | sh` ✓、`cat f | bash` ✓、
	// `echo x | tr y | bash` ✓ 这一类**默认就能打到** ✗ ⇒ ⇒ **必须按默认可达来防** ✓✓。
	//
	// ⚠️ **跑在「引号屏蔽文本」上** ✓（`useMarked=false` ✓）⇒
	// ⇒ **引号内的 `|` 被遮蔽** ✓ ⇒ ⇒ `echo "a | b"` **不会**误判 ✓✓
	// ⇒ ⇒ 而引号外的 `|` **原样保留** ✓ ⇒ ⇒ 正是我们要匹配的 ✓✓。
	{regexp.MustCompile(`(?i)\|[ \t]*(sudo[ \t]+)?(sh|bash|zsh|ksh|dash|pwsh|powershell|iex|invoke-expression)\b`), "管道给 shell 执行（任意来源的内容管道给 shell）", false},
}

// fork bomb 无命令词，位置无关，跑在引号屏蔽文本上。
var forkBombRegex = regexp.MustCompile(`:[ \t]*\([ \t]*\)[ \t]*\{[ \t]*:[ \t]*\|[ \t]*:[ \t]*&[ \t]*\}[ \t]*;[ \t]*:`)

// 解码后管道给 shell：命令混淆（Dangerous 层，不是硬线——合法用法存在）。
var decodePipeRegex = regexp.MustCompile(`(?i)\b(base64|base32|xxd)\b[^\n]*(-d\b|--decode|-r\b)[^\n]*\|[ \t]*(sh|bash|zsh|ksh|dash)\b`)

// 敏感系统文件：写入即硬线。
var sensitiveFiles = []string{
	"/etc/passwd", "/etc/shadow", "/etc/sudoers", "/etc/ssh/sshd_config",
	"c:\\windows\\system32\\config\\sam", "c:\\windows\\system32\\config\\security",
}

// ---------------------------------------------------------------------------
// 外泄 / 硬编码 secret 规则（对应 Hermes tools/threat_patterns.py）
// ---------------------------------------------------------------------------

// maxExfilScanBytes 是外泄扫描的单行长度上限（64 KiB）。
// 超长内容只扫描前 64 KiB，避免超长输入把正则拖垮。
const maxExfilScanBytes = 64 << 10

// exfilWindowChars 是“命令词 → 命中内容”之间的同行窗口（Hermes 用 2048）。
// 这里按字节切片实现（Go 的 RE2 重复次数上限是 1000，写不出 {0,2048}）。
const exfilWindowChars = 2048

// secretVarSuffix 是疑似凭据的环境变量名后缀：
// KEY / TOKEN / SECRET / PASSWORD / CREDENTIAL（可带复数 S）。
const secretVarSuffix = `(?:key|token|secret|password|credential)s?`

// exfilRules 是“把凭据往外带”的规则表。
//
// 命中只升级为 Dangerous（走人工审批），**不做硬拒**：误报代价只是多问一次。
// 宁可漏报也不误报：窗口收窄、变量名后缀精确匹配。
//
// 同行窗口（命令词之后的 2048 字符）在代码里按切片实现，不用正则量词：
// Go 的 RE2 重复次数上限是 1000，写不出 {0,2048}。
type exfilRule struct {
	command *regexp.Regexp // 命令词
	target  *regexp.Regexp // 窗口内要找的内容
	desc    string
}

var exfilRules = []exfilRule{
	{
		command: regexp.MustCompile(`(?i)\b(?:curl|wget)\b`),
		target:  regexp.MustCompile(`(?i)\$\w*` + secretVarSuffix + `\b`),
		desc:    "通过 curl/wget 引用疑似凭据环境变量（可能外传密钥）",
	},
	{
		command: regexp.MustCompile(`(?i)\bcat\b`),
		// 凭据文件名必须是一个独立的路径片段：前面不能紧跟字母数字，
		// 否则 notes.env.md 这类普通文件会被误判。
		target: regexp.MustCompile(`(?i)(?:^|[^\w])(?:\.env|credentials|\.netrc|\.pgpass|\.npmrc|\.pypirc)\b`),
		desc:   "读取疑似凭据文件（.env/.netrc/.pgpass 等）",
	},
}

// matchExfilRule 判断某条规则是否命中：
// 命令词之后的同行窗口（exfilWindowChars 字节）内出现目标模式即命中。
func matchExfilRule(rule exfilRule, text string) bool {
	for _, loc := range rule.command.FindAllStringIndex(text, -1) {
		window := text[loc[1]:]
		if len(window) > exfilWindowChars {
			window = window[:exfilWindowChars]
		}
		if rule.target.MatchString(window) {
			return true
		}
	}
	return false
}

// hardcodedSecretRe 匹配“名称 = 值”形式的硬编码凭据（api key/token/secret/password）。
var hardcodedSecretRe = regexp.MustCompile(`(?i)(api[ _-]?key|token|secret|password)\s*[=:]\s*["']?([A-Za-z0-9+/=_-]{20,})["']?`)

// shoutyEnvNameRe 匹配 SHOUTY_SNAKE 形态的环境变量名。
// 这种形态是“引用变量名”而不是“硬编码凭据”，按 Hermes 的口径不判。
var shoutyEnvNameRe = regexp.MustCompile(`^[A-Z0-9]+(_[A-Z0-9]+){2,}$`)

// classifyExfilLine 对一行命令做“外泄 / 硬编码 secret”判定。
//
// 判定口径：命中只升级为 Dangerous（走人工审批），不做硬拒。
// 三道防线：
//  1. 不可见 Unicode 检测（必须在 NFKC 之前做，否则会被归一化吃掉）；
//  2. NFKC 归一化（全角/兼容字符折叠成 ASCII，防同形绕过）；
//  3. 模式表 + 硬编码凭据字面量。
func classifyExfilLine(text string) []string {
	if text == "" {
		return nil
	}
	if len(text) > maxExfilScanBytes {
		text = text[:maxExfilScanBytes]
	}
	var reasons []string
	if cp := invisibleUnicodeCodePoint(text); cp != "" {
		reasons = append(reasons, "命令含不可见 Unicode 字符 U+"+cp+"（可能是绕过手法）")
	}
	normalized := norm.NFKC.String(text)
	for _, rule := range exfilRules {
		if matchExfilRule(rule, normalized) {
			reasons = append(reasons, rule.desc)
		}
	}
	for _, m := range hardcodedSecretRe.FindAllStringSubmatch(normalized, -1) {
		if shoutyEnvNameRe.MatchString(m[2]) {
			// 形如 MYPLUGIN_APP_PASSWORD：引用的是变量名，不是硬编码凭据。
			continue
		}
		reasons = append(reasons, "疑似硬编码凭据（"+m[1]+"）")
		break
	}
	return reasons
}

// invisibleUnicodeCodePoint 返回文本里第一个不可见 / 方向控制字符的十六进制码点。
//
// 覆盖 Hermes threat_patterns.py:107-113 的集合：ZWSP/ZWNJ/ZWJ/2060/2062/2063/FEFF、
// LTR/RTL 嵌入与覆盖（202A-202E）、LTR/RTL isolate 与 pop（2066-2069）。
func invisibleUnicodeCodePoint(text string) string {
	for _, r := range text {
		switch {
		case r == 0x200b || r == 0x200c || r == 0x200d,
			r == 0x2060 || r == 0x2062 || r == 0x2063, r == 0xfeff,
			r >= 0x202a && r <= 0x202e,
			r >= 0x2066 && r <= 0x2069:
			return fmt.Sprintf("%04X", r)
		}
	}
	return ""
}

// ClassifyCommand 对命令做风险分级（无沙盒目录上下文）。
func ClassifyCommand(command string) CommandRisk {
	return ClassifyCommandIn(command, "")
}

// ClassifyCommandIn 结合沙盒工作目录做风险分级：
// 写入工作目录之外的目标会被判 Dangerous。
func ClassifyCommandIn(command, workdir string) CommandRisk {
	return classifyCommand(command, workdir, 0)
}

// classifyCommand 是分级核心；depth 用于限制 shell 载体递归深度。
func classifyCommand(command, workdir string, depth int) CommandRisk {
	command = strings.TrimSpace(command)
	if command == "" {
		return CommandRisk{Level: RiskSafe}
	}
	tokens, err := splitTokens(command)
	if err != nil {
		return CommandRisk{Level: RiskDangerous, Reasons: []string{"命令引号未闭合，无法安全分析"}}
	}
	if len(tokens) == 0 {
		return CommandRisk{Level: RiskSafe}
	}

	var blocked, dangerous, needs []string

	// 1. 位置无关的硬线规则跑在引号屏蔽文本上；对 shell 载体（sh -c 等）下钻原串。
	masked := maskQuotedProse(command)
	marked := markCommandStarts(command)
	if depth < 4 {
		for _, re := range hardlineRegexes {
			matchText := masked
			if re.re.String() != "" && strings.HasPrefix(re.re.String(), `(?i)(^|\n)`) {
				matchText = marked
			}
			if re.re.MatchString(strings.ToLower(matchText)) {
				blocked = append(blocked, re.desc)
			}
		}
	}
	if forkBombRegex.MatchString(masked) {
		blocked = append(blocked, "fork bomb（进程炸弹）")
	}
	if decodePipeRegex.MatchString(marked) {
		dangerous = append(dangerous, "解码后管道给 shell（疑似命令混淆）")
	}

	// 2. 逐条命令（按真实分隔符切分）做 token 级判定。
	lines := strings.Split(betweenLines(marked), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// 外泄 / 硬编码 secret 判定（Hermes tools/threat_patterns.py 的对应规则）。
		// 只升级为 Dangerous（走人工审批），不做硬拒。
		dangerous = append(dangerous, classifyExfilLine(line)...)
		lt, err := splitTokens(line)
		if err != nil || len(lt) == 0 {
			continue
		}
		b, d, n := classifyLine(lt, workdir, depth)
		blocked = append(blocked, b...)
		dangerous = append(dangerous, d...)
		needs = append(needs, n...)
	}

	// 3. shell 载体递归（cmd /c "del x"、sh -c、powershell -Command）。
	if depth < 4 {
		for _, payload := range carrierPayloads(tokens) {
			r := classifyCommand(payload, workdir, depth+1)
			switch r.Level {
			case RiskBlocked:
				blocked = append(blocked, "shell 载体命令："+strings.Join(r.Reasons, "；"))
			case RiskDangerous:
				dangerous = append(dangerous, "shell 载体命令："+strings.Join(r.Reasons, "；"))
			case RiskNeedsApproval:
				needs = append(needs, "shell 载体命令："+strings.Join(r.Reasons, "；"))
			}
		}
	}

	// 4. PowerShell 编码命令：能解码就按解码内容再判，解不开按不透明执行处理。
	if depth < 4 {
		if enc := powershellEncodedPayload(tokens); enc != "" {
			decoded := decodePowerShellEncoded(enc)
			if decoded == "" {
				dangerous = append(dangerous, "PowerShell -EncodedCommand 编码命令（无法解码，拒绝按不透明执行处理）")
			} else {
				r := classifyCommand(decoded, workdir, depth+1)
				switch r.Level {
				case RiskBlocked:
					blocked = append(blocked, "PowerShell 编码命令解码后命中硬线规则："+strings.Join(r.Reasons, "；"))
				case RiskDangerous:
					dangerous = append(dangerous, "PowerShell 编码命令解码后危险："+strings.Join(r.Reasons, "；"))
				case RiskNeedsApproval:
					needs = append(needs, "PowerShell 编码命令解码后需审批："+strings.Join(r.Reasons, "；"))
				default:
					dangerous = append(dangerous, "PowerShell -EncodedCommand 编码命令（不透明执行）")
				}
			}
		}
	}

	switch {
	case len(blocked) > 0:
		return CommandRisk{Level: RiskBlocked, Reasons: dedupe(blocked)}
	case len(dangerous) > 0:
		return CommandRisk{Level: RiskDangerous, Reasons: dedupe(dangerous)}
	case len(needs) > 0:
		return CommandRisk{Level: RiskNeedsApproval, Reasons: dedupe(needs)}
	default:
		return CommandRisk{Level: RiskSafe}
	}
}

// betweenLines 原样返回标记文本（便于阅读调用语义）。
func betweenLines(marked string) string { return marked }

// classifyLine 对一行已分词命令做规则判定。
func classifyLine(tokens []string, workdir string, depth int) (blocked, dangerous, needs []string) {
	lower := make([]string, len(tokens))
	for i, t := range tokens {
		lower[i] = strings.ToLower(t)
	}
	first := commandName(tokens[0])

	// ---- 破坏性工具（任意 token 位置，覆盖 xargs rm / cmd /c del 等嵌套）----
	for i, tok := range lower {
		name := commandName(tok)
		desc, ok := dangerousTools[name]
		if !ok {
			continue
		}
		switch name {
		case "rm":
			recursive := false
			for _, arg := range lower[i+1:] {
				if arg == "--recursive" || (strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "r")) {
					recursive = true
				}
			}
			rootTarget := ""
			for _, arg := range lower[i+1:] {
				if _, protected := protectedRoots[arg]; protected {
					rootTarget = arg
					break
				}
			}
			if recursive && rootTarget != "" {
				blocked = append(blocked, fmt.Sprintf("递归删除根/系统目录（rm %s）", rootTarget))
			} else if recursive {
				dangerous = append(dangerous, desc+"，且带递归参数")
			} else {
				dangerous = append(dangerous, desc)
			}
		default:
			dangerous = append(dangerous, desc)
		}
	}

	// ---- chmod / chown：单独一遍（**不能**放在上面那个循环里）----
	//
	// ⚠️ 上面那个循环开头是 `desc, ok := dangerousTools[name]; if !ok { continue }`，
	// 而 dangerousTools 里**没有** chmod / chown ⇒ 写在那里的 case 是**死代码**，
	// 于是 `chmod 777 /etc/nginx`、`chown -R root /srv` 全部被判 Safe、**完全不审批**
	// （Hermes 在 approval_detection.py:301-304 明确拦这两条）。
	// 现在单独成环：按 token 顺序找到 chmod/chown，再看它后面的参数。
	for i, tok := range lower {
		switch commandName(tok) {
		case "chmod":
			if hasWorldWritable(lower[i+1:]) {
				if rootWriteTarget(lower[i+1:]) {
					blocked = append(blocked, "chmod 777 根目录（放开全系统写权限）")
				} else {
					dangerous = append(dangerous, "放开写权限（chmod 777/666）")
				}
			} else {
				needs = append(needs, "修改文件权限（chmod）")
			}
		case "chown":
			if hasRootOwner(lower[i+1:]) {
				dangerous = append(dangerous, "递归 chown 到 root")
			} else {
				needs = append(needs, "修改文件属主（chown）")
			}
		}
	}

	// ---- 硬线：磁盘/引导/注册表批量删除 ----
	switch first {
	case "mkfs":
		blocked = append(blocked, "格式化文件系统（mkfs）")
	case "bcdedit":
		blocked = append(blocked, "修改引导配置（bcdedit）")
	case "format":
		if hasDriveLetter(lower[1:]) {
			blocked = append(blocked, "格式化系统盘（format X:）")
		}
	case "diskpart":
		if containsAny(lower[1:], "clean") {
			blocked = append(blocked, "diskpart clean（清空磁盘分区）")
		}
	}
	for i, tok := range lower {
		if strings.HasPrefix(tok, "mkfs") {
			blocked = append(blocked, "格式化文件系统（mkfs）")
			break
		}
		_ = i
	}
	for i, tok := range lower {
		if tok == "dd" || strings.HasSuffix(tok, "/dd") {
			if ddWritesDevice(lower[i+1:]) {
				blocked = append(blocked, "dd 写入裸块设备（of=/dev/...）")
			} else if !containsString(dangerous, dangerousTools["dd"]) {
				dangerous = append(dangerous, dangerousTools["dd"])
			}
		}
	}
	for i, tok := range lower {
		if tok == "reg" || tok == "reg.exe" {
			if i+1 < len(lower) && lower[i+1] == "delete" {
				if containsAny(lower[i+2:], "/f") && hasMachineRegistryRoot(lower[i+2:]) {
					blocked = append(blocked, "批量删除系统注册表项（reg delete ... /f）")
				} else {
					dangerous = append(dangerous, "删除注册表项（reg delete）")
				}
			}
			if i+1 < len(lower) && lower[i+1] == "add" && hasRunKeyPath(lower[i+2:]) {
				dangerous = append(dangerous, "写入注册表自启动项（reg add ... Run）")
			}
		}
	}
	// kill -1 / kill -9 -1 杀光所有进程
	if first == "kill" || first == "killall" {
		onlyFlags := true
		hasMinusOne := false
		for _, arg := range lower[1:] {
			if arg == "-1" {
				hasMinusOne = true
				continue
			}
			if !strings.HasPrefix(arg, "-") {
				onlyFlags = false
			}
		}
		if onlyFlags && hasMinusOne {
			blocked = append(blocked, "结束系统所有进程（kill -1）")
		}
	}

	// ---- 提权 ----
	for _, tok := range lower {
		if _, ok := privilegeEscalationTools[commandName(tok)]; ok {
			dangerous = append(dangerous, "提权操作（"+commandName(tok)+"）")
		}
	}
	// PowerShell 的 Start-Process -Verb RunAs
	if first == "start-process" && containsAny(lower[1:], "runas") {
		dangerous = append(dangerous, "以管理员身份启动进程（Start-Process -Verb RunAs）")
	}
	// 提权包装后的命令内容同样要判（sudo rm -rf / 已在 rm 规则里覆盖）。

	// ---- 网络外传 ----
	for i, tok := range lower {
		name := commandName(tok)
		if name == "curl" || name == "wget" {
			if hasUploadFlag(lower[i+1:]) {
				dangerous = append(dangerous, "通过 curl/wget 上传本地内容（可能外传数据）")
			}
		}
	}

	// ---- Windows 持续化 / 服务 / ACL / 备份 ----
	for i, tok := range lower {
		name := commandName(tok)
		switch name {
		case "sc":
			if i+1 < len(lower) && containsString(lower[i+1:], "create") || i+1 < len(lower) && containsString(lower[i+1:], "config") {
				dangerous = append(dangerous, "创建/修改 Windows 服务（sc）")
			}
			if i+1 < len(lower) && (containsString(lower[i+1:], "stop") || containsString(lower[i+1:], "delete")) {
				dangerous = append(dangerous, "停止/删除 Windows 服务（sc）")
			}
		case "icacls":
			if containsAny(lower[i+1:], "/reset") {
				dangerous = append(dangerous, "重置 ACL（icacls /reset）")
			} else if containsAny(lower[i+1:], "/grant") && containsAny(lower[i+1:], "everyone", "*s-1-1-0") {
				dangerous = append(dangerous, "给 Everyone 授权（icacls /grant）")
			} else {
				needs = append(needs, "修改 ACL（icacls）")
			}
		case "systemctl":
			if i+1 < len(lower) && containsAny(lower[i+1:], "stop", "restart", "disable", "mask", "enable", "start") {
				dangerous = append(dangerous, "控制系统服务（systemctl）")
			}
		case "service":
			if i+1 < len(lower) && containsAny(lower[i+1:], "stop", "restart", "start") {
				dangerous = append(dangerous, "控制系统服务（service）")
			}
		case "set-itemproperty", "new-itemproperty":
			if containsAny(lower[1:], "\\run", "runonce", "startup") {
				dangerous = append(dangerous, "写入自启动注册表/启动目录")
			}
		case "cipher":
			// 已在 dangerousTools 里覆盖
		}
	}

	// ---- git 危险动作 ----
	if first == "git" {
		if containsString(lower[1:], "push") || containsString(lower[1:], "clean") {
			needs = append(needs, "git 远端推送/清理（git push/clean）")
		}
		if containsString(lower[1:], "reset") && containsString(lower[1:], "--hard") {
			needs = append(needs, "git 硬重置（git reset --hard）")
		}
	}

	// ---- 包安装 ----
	if _, ok := packageManagers[first]; ok {
		if containsAny(lower[1:], "install", "add", "remove", "uninstall", "upgrade", "update", "purge", "i", "-s") {
			needs = append(needs, "安装/卸载软件包（"+first+"）")
		}
	}

	// ---- 写/改文件动作 ----
	switch first {
	case "mv", "cp", "rsync", "install":
		needs = append(needs, "复制/移动文件（"+first+"）")
	case "tee":
		needs = append(needs, "写入文件（tee）")
	case "sed":
		if hasInPlaceFlag(lower[1:]) {
			needs = append(needs, "原地修改文件（sed -i）")
		}
	case "set-content", "add-content", "out-file", "new-item":
		needs = append(needs, "写文件（"+first+"）")
	case "truncate":
		needs = append(needs, "截断文件（truncate）")
	case "patch":
		needs = append(needs, "打补丁（patch）")
	case "ln":
		needs = append(needs, "创建链接（ln）")
	case "attrib":
		needs = append(needs, "修改文件属性（attrib）")
	}

	// ---- 写入目标越界检查（重定向 + 上述写动作的目标）----
	targets := append(redirectTargets(tokensToLine(lower)), collectWriteTargets(first, lower)...)
	for _, target := range targets {
		b, lvl, reason := classifyWriteTarget(target, workdir)
		if b {
			blocked = append(blocked, reason)
			continue
		}
		switch lvl {
		case RiskDangerous:
			dangerous = append(dangerous, reason)
		case RiskNeedsApproval:
			needs = append(needs, reason)
		}
	}

	return blocked, dangerous, needs
}

// tokensToLine 把已分词命令还原成以单空格分隔的行（用于重定向目标扫描）。
func tokensToLine(tokens []string) string { return strings.Join(tokens, " ") }

// redirectTargets 扫描重定向（> / >> / 2> / &>）的文件目标，引号内不误判。
func redirectTargets(line string) []string {
	var out []string
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c != '>' {
			continue
		}
		j := i + 1
		if j < len(line) && line[j] == '>' {
			j++
		}
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j < len(line) && (line[j] == '"' || line[j] == '\'') {
			q := line[j]
			j++
			start := j
			for j < len(line) && line[j] != q {
				j++
			}
			if j > start {
				out = append(out, line[start:j])
			}
			i = j
			continue
		}
		start := j
		for j < len(line) && !strings.ContainsRune(" \t;&|<>()", rune(line[j])) {
			j++
		}
		if j > start {
			out = append(out, line[start:j])
		}
		i = j - 1
	}
	return out
}

// collectWriteTargets 提取写动作的目标路径（cp/mv 最后一个参数、tee 参数、dd of=、sed -i 文件）。
func collectWriteTargets(first string, tokens []string) []string {
	switch first {
	case "cp", "mv", "rsync", "install", "ln":
		for i := len(tokens) - 1; i >= 1; i-- {
			if !strings.HasPrefix(tokens[i], "-") {
				return []string{tokens[i]}
			}
		}
	case "tee":
		var out []string
		for _, t := range tokens[1:] {
			if !strings.HasPrefix(t, "-") {
				out = append(out, t)
			}
		}
		return out
	case "dd":
		var out []string
		for _, t := range tokens[1:] {
			if strings.HasPrefix(t, "of=") {
				out = append(out, strings.TrimPrefix(t, "of="))
			}
		}
		return out
	case "sed":
		for i := len(tokens) - 1; i >= 1; i-- {
			if !strings.HasPrefix(tokens[i], "-") {
				return []string{tokens[i]}
			}
		}
	case "truncate", "set-content", "add-content", "out-file":
		for i := len(tokens) - 1; i >= 1; i-- {
			if !strings.HasPrefix(tokens[i], "-") {
				return []string{tokens[i]}
			}
		}
	}
	return nil
}

// classifyWriteTarget 判定一个写入目标的风险。
// workdir 为空时只能按“系统路径”启发（保守降级为 NeedsApproval）。
func classifyWriteTarget(target, workdir string) (bool, RiskLevel, string) {
	t := strings.Trim(strings.TrimSpace(target), "\"'")
	if t == "" || t == "/dev/null" || strings.EqualFold(t, "nul") || strings.EqualFold(t, "$null") || t == "/dev/stdout" || t == "/dev/stderr" {
		return false, RiskSafe, ""
	}
	lowerT := strings.ToLower(strings.ReplaceAll(t, "\\", "/"))
	for _, sensitive := range sensitiveFiles {
		if strings.Contains(lowerT, strings.ReplaceAll(sensitive, "\\", "/")) {
			return true, RiskBlocked, "写入敏感系统文件：" + t
		}
	}
	if strings.HasPrefix(t, "..") {
		return false, RiskDangerous, "写入沙盒工作目录之外：" + t
	}
	if isAbsolutePath(t) {
		if workdir != "" {
			if pathInside(workdir, t) {
				return false, RiskNeedsApproval, "写入沙盒内文件：" + t
			}
			return false, RiskDangerous, "写入沙盒工作目录之外：" + t
		}
		if isSystemPath(lowerT) {
			return false, RiskDangerous, "写入系统路径：" + t
		}
		return false, RiskNeedsApproval, "写入绝对路径：" + t
	}
	return false, RiskNeedsApproval, "写入沙盒内文件：" + t
}

// isAbsolutePath 兼容 POSIX、Windows 盘符、UNC 与 ~ / $HOME 形式。
func isAbsolutePath(p string) bool {
	if strings.HasPrefix(p, "~") || strings.HasPrefix(p, "$home") || strings.HasPrefix(p, "${home}") {
		return true
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return true
	}
	if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') && isDriveLetter(p[0]) {
		return true
	}
	return false
}

// pathInside 判断 target 是否位于 workdir 之内（大小写不敏感的 Windows 兼容比较）。
func pathInside(workdir, target string) bool {
	w := target
	if strings.HasPrefix(w, "~") || strings.HasPrefix(w, "$home") || strings.HasPrefix(w, "${home}") {
		return false
	}
	if len(w) >= 3 && w[1] == ':' && (w[2] == '\\' || w[2] == '/') {
		w = w[2:] // 只比较盘符后的路径，盘符不同则视为外部
	}
	w = strings.ReplaceAll(w, "\\", "/")
	base := strings.ReplaceAll(workdir, "\\", "/")
	base = strings.TrimSuffix(base, "/")
	if base == "" {
		return false
	}
	lowerW := strings.ToLower(w)
	lowerBase := strings.ToLower(base)
	return lowerW == lowerBase || strings.HasPrefix(lowerW, lowerBase+"/")
}

// isSystemPath 是一组典型系统目录前缀（无 workdir 时的保守判定）。
func isSystemPath(lowerPath string) bool {
	for _, prefix := range []string{
		"/etc/", "/usr/", "/var/", "/boot/", "/bin/", "/sbin/", "/lib/", "/dev/", "/proc/", "/sys/",
		"/root/", "/private/etc/", "c:/windows/", "c:/program files", "c:/programdata/",
	} {
		if strings.HasPrefix(lowerPath, prefix) || lowerPath == strings.TrimSuffix(prefix, "/") {
			return true
		}
	}
	return false
}

func isDriveLetter(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }

func hasDriveLetter(args []string) bool {
	for _, a := range args {
		a = strings.Trim(a, "\"'")
		if len(a) >= 2 && a[1] == ':' && isDriveLetter(a[0]) {
			return true
		}
	}
	return false
}

func hasWorldWritable(args []string) bool {
	for _, a := range args {
		switch strings.Trim(a, "\"'") {
		case "777", "666", "o+rwx", "a+rwx", "o+w", "a+w":
			return true
		}
	}
	return false
}

func rootWriteTarget(args []string) bool {
	for _, a := range args {
		if _, ok := protectedRoots[strings.ToLower(strings.Trim(a, "\"'"))]; ok {
			return true
		}
	}
	return false
}

func hasRootOwner(args []string) bool {
	for _, a := range args {
		if a == "root" || a == "root:root" {
			return true
		}
	}
	return false
}

func ddWritesDevice(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "of=/dev/") {
			return true
		}
	}
	return false
}

func hasMachineRegistryRoot(args []string) bool {
	for _, a := range args {
		up := strings.ToUpper(a)
		if strings.Contains(up, "HKLM") || strings.Contains(up, "HKEY_LOCAL_MACHINE") ||
			strings.Contains(up, "HKCR") || strings.Contains(up, "HKEY_CLASSES_ROOT") {
			return true
		}
	}
	return false
}

func hasRunKeyPath(args []string) bool {
	for _, a := range args {
		lower := strings.ToLower(a)
		if strings.Contains(lower, "\\run") || strings.Contains(lower, "runonce") || strings.Contains(lower, "/run") {
			return true
		}
	}
	return false
}

func hasUploadFlag(args []string) bool {
	for _, a := range args {
		lower := strings.ToLower(a)
		if strings.HasPrefix(lower, "--data") || strings.HasPrefix(lower, "--form") ||
			strings.HasPrefix(lower, "--upload-file") || strings.HasPrefix(lower, "--json") ||
			strings.HasPrefix(lower, "--post-data") || strings.HasPrefix(lower, "--body-data") {
			return true
		}
		if strings.HasPrefix(lower, "-") && !strings.HasPrefix(lower, "--") && len(lower) > 1 {
			// 短选项：-d/-F/-T 携带请求体或上传文件（-D/-f/-t 不算）
			for _, ch := range lower[1:] {
				if ch == 'd' || ch == 'F' || ch == 'T' {
					return true
				}
			}
		}
	}
	return false
}

func hasInPlaceFlag(args []string) bool {
	for _, a := range args {
		if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" {
			return true
		}
	}
	return false
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func containsAny(list []string, wants ...string) bool {
	for _, s := range list {
		for _, w := range wants {
			if s == w {
				return true
			}
		}
	}
	return false
}

// matchDenyRuleLocked 检查命令是否命中用户级禁止规则。
//
// 模式语义（fnmatch 风格）：
//   - `*` 匹配任意字符序列（**含** `/`）；
//   - `?` 匹配任意单个字符；
//   - **不支持** `[...]` 字符类（写出来的 `[` 就是字面量）。
//     禁止规则的实际用法几乎只用 `*`，把语义收窄比实现一半更安全 ✓
//     （要精确匹配某条命令，直接写完整命令即可 ✓）。
//
// 比较**大小写不敏感**（Windows 上命令名不区分大小写 ✓）。
//
// 调用方必须持有 g.mu。
func (g *Gate) matchDenyRuleLocked(command string) (string, bool) {
	if len(g.opts.DenyRules) == 0 {
		return "", false
	}
	lower := strings.ToLower(strings.TrimSpace(command))
	if lower == "" {
		return "", false
	}
	for _, raw := range g.opts.DenyRules {
		pattern := strings.ToLower(strings.TrimSpace(raw))
		if pattern == "" {
			continue
		}
		if matchGlobPattern(pattern, lower) {
			return raw, true
		}
	}
	return "", false
}

// matchGlobPattern 按 glob 风格匹配（`*` / `?`）。
//
// ⚠️ 与 Go 标准库 `path.Match` 的关键区别：这里 `*` **会**跨越 `/`
// （fnmatch 的行为），而 path.Match 的 `*` 不会 ——
// 禁止规则匹配的是**整条命令**，用户写 `rm -rf *` 时期望的是
// 「任何以 rm -rf 开头的命令」，而不是「同一层目录下的文件」✓。
//
// 经典双指针 + 回溯，复杂度 O(len(pattern) * len(s)) —— 对命令长度完全够用。
func matchGlobPattern(pattern, s string) bool {
	var (
		p          int
		i          int
		star       = -1
		matchPoint int
	)
	for i < len(s) {
		switch {
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == s[i]):
			p++
			i++
		case p < len(pattern) && pattern[p] == '*':
			star = p
			matchPoint = i
			p++
		case star >= 0:
			// 回溯：让上一个 `*` 多吞一个字符。
			p = star + 1
			matchPoint++
			i = matchPoint
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// carrierPayloads 提取 shell 载体的执行载荷（cmd /c、sh -c、powershell -Command 等）。
func carrierPayloads(tokens []string) []string {
	if len(tokens) < 2 {
		return nil
	}
	name := commandName(tokens[0])
	flags, ok := carrierFlagMap[name]
	if !ok {
		return nil
	}
	for i := 1; i < len(tokens); i++ {
		flag := strings.ToLower(tokens[i])
		if !containsString(flags, flag) {
			continue
		}
		rest := tokens[i+1:]
		if len(rest) == 0 {
			return nil
		}
		return []string{strings.Join(rest, " ")}
	}
	return nil
}

// carrierFlagMap 是 shell 载体命令 → 承载代码的参数。
var carrierFlagMap = map[string][]string{
	"sh": {"-c"}, "bash": {"-c"}, "zsh": {"-c"}, "dash": {"-c"}, "ksh": {"-c"},
	"cmd":        {"/c", "/k"},
	"powershell": {"-command", "-c"}, "pwsh": {"-command", "-c"},
}

// powershellEncodedPayload 提取 PowerShell -EncodedCommand 的 base64 负载。
func powershellEncodedPayload(tokens []string) string {
	if len(tokens) < 2 {
		return ""
	}
	name := commandName(tokens[0])
	if name != "powershell" && name != "pwsh" {
		return ""
	}
	for i := 1; i < len(tokens)-1; i++ {
		switch strings.ToLower(tokens[i]) {
		case "-encodedcommand", "-enc", "-e":
			return strings.Trim(tokens[i+1], "\"'")
		}
	}
	return ""
}

// decodePowerShellEncoded 解码 PowerShell 的 base64（优先 UTF-16LE，回退 UTF-8）。
func decodePowerShellEncoded(payload string) string {
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(payload)
	}
	if err != nil || len(raw) == 0 {
		return ""
	}
	// UTF-16LE：每个字符两字节，低字节在前。
	if len(raw)%2 == 0 {
		units := make([]uint16, 0, len(raw)/2)
		ascii := 0
		for i := 0; i+1 < len(raw); i += 2 {
			u := uint16(raw[i]) | uint16(raw[i+1])<<8
			units = append(units, u)
			if u < 128 && u >= 32 {
				ascii++
			}
		}
		if ascii >= len(units)/2 {
			return string(utf16.Decode(units))
		}
	}
	if utf8Valid(raw) {
		return string(raw)
	}
	return ""
}

// utf8Valid 是 utf8.ValidString 的轻量替代（避免额外导入阅读负担）。
func utf8Valid(b []byte) bool {
	for len(b) > 0 {
		if b[0] < 0x80 {
			b = b[1:]
			continue
		}
		var n int
		switch {
		case b[0]&0xE0 == 0xC0:
			n = 2
		case b[0]&0xF0 == 0xE0:
			n = 3
		case b[0]&0xF8 == 0xF0:
			n = 4
		default:
			return false
		}
		if len(b) < n {
			return false
		}
		b = b[n:]
	}
	return true
}

func dedupe(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

// ---------------------------------------------------------------------------
// 审批模式与状态机
// ---------------------------------------------------------------------------

// ApprovalMode 是审批模式。
type ApprovalMode string

// 审批模式常量。
const (
	ModeAsk       ApprovalMode = "ask"       // 默认：非 Safe 命令等待人工审批
	ModeYolo      ApprovalMode = "yolo"      // 自动放行非 Blocked（仅会话级，永不落盘）
	ModeAllowlist ApprovalMode = "allowlist" // 只放行永久允许条目，其余非 Safe 拒绝
	ModeDeny      ApprovalMode = "deny"      // 自动拒绝非 Safe
)

// ParseApprovalMode 宽容解析模式名。
func ParseApprovalMode(s string) ApprovalMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "yolo", "auto", "off":
		return ModeYolo
	case "allowlist", "allow-list":
		return ModeAllowlist
	case "deny", "block":
		return ModeDeny
	default:
		return ModeAsk
	}
}

// ApprovalOptions 是审批门的运行参数。
type ApprovalOptions struct {
	Mode             ApprovalMode
	BreakerThreshold int           // 连续拒绝熔断阈值；<=0 关闭
	BreakerCooldown  time.Duration // 熔断冷却时间
	AutoApproveSafe  bool          // Safe 命令免审
	AskWait          time.Duration // Ask 模式等待人工的时长；0 = 立即失败关闭
	Smart            SmartJudge    // 可选守卫模型；nil = 跳过
	StatePath        string        // 永久允许列表文件；空 = <instance>/data/approval_state.json
	// DenyRules 是用户级的「永远不许」规则（对应 Hermes 的 approvals.deny）。
	//
	// 语义：glob 风格（`*` / `?`），大小写不敏感；
	// 命中即拒绝，且**不可**被 Yolo / 会话已批准 / 永久允许列表绕过 ✓。
	// 为空（默认）= 行为完全不变 ✓。
	DenyRules []string
}

// DefaultApprovalOptions 返回默认参数（对应 config 默认值）。
func DefaultApprovalOptions() ApprovalOptions {
	return ApprovalOptions{
		Mode:             ModeAsk,
		BreakerThreshold: 3,
		BreakerCooldown:  5 * time.Minute,
		AutoApproveSafe:  true,
		AskWait:          30 * time.Second,
	}
}

// Decision 是一次审批判定的结果。
type Decision struct {
	Approved  bool   `json:"approved"`
	Source    string `json:"source"` // hardline/allowlist/session_approved/yolo/mode_*/smart/human/timeout/pending/cancelled
	Reason    string `json:"reason"`
	RequestID string `json:"request_id,omitempty"`
}

// CommandApprover 是命令审批门的对外接口（computer / maisaka 注入用）。
type CommandApprover interface {
	ApproveCommand(ctx context.Context, session, tool, command, workdir string) Decision
}

// PendingRequest 是一条待人工审批的请求。
type PendingRequest struct {
	ID        string    `json:"id"`
	Session   string    `json:"session"`
	Tool      string    `json:"tool"`
	Command   string    `json:"command"`
	Risk      string    `json:"risk"`
	Reasons   []string  `json:"reasons,omitempty"`
	Signature string    `json:"signature,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// SmartDenied 表示这条请求**先被守卫模型拒绝过**，
	// 是因为「有人工在场」才回落到人工审批的。
	//
	// 用途：①让操作员在审批卡片上看到「判官认为危险」这个前提 ✓；
	// ②批准时**强制不写入永久允许列表** ⇒ 只给**一次性**覆盖 ✓
	// （对应 Hermes approval.py:843、:855-861：smart_denied 时不给持久授权 ✓）。
	SmartDenied bool `json:"smart_denied,omitempty"`
}

// PermanentEntry 是永久允许列表的条目。
type PermanentEntry struct {
	Signature  string    `json:"signature"`
	Command    string    `json:"command"`
	FirstToken string    `json:"first_token"`
	CreatedAt  time.Time `json:"created_at"`
}

// ApprovalAuditEntry 是一条审批审计记录。
type ApprovalAuditEntry struct {
	Time     time.Time `json:"time"`
	Session  string    `json:"session"`
	Tool     string    `json:"tool"`
	Command  string    `json:"command"`
	Risk     string    `json:"risk"`
	Approved bool      `json:"approved"`
	Source   string    `json:"source"`
	Reason   string    `json:"reason"`
}

// sessionState 是会话级审批状态。
type sessionState struct {
	mode       *ApprovalMode
	yolo       bool
	approved   map[string]struct{}
	denials    int
	denyMode   bool
	denyUntil  time.Time
	denyReason string
}

// pendingEntry 是一条在途审批请求（channel 广播决议）。
type pendingEntry struct {
	req PendingRequest
	ch  chan Decision
	// decision / decided 记录这条请求的最终决议。
	//
	// ch 被**关闭**（而不是往里写一个值）来表示决议产生：关闭是广播，
	// 所有等待方都会被唤醒。早先实现往缓冲 channel 里写一个值，
	// 于是同一条去重后的请求只唤醒**一个**等待方——另一个等待方
	// 拿到零值 Decision（Approved=false、Source=""），把「已批准」
	// 的命令误判成「被拒绝」。
	decision Decision
	decided  bool
}

// Gate 是命令审批门。
type Gate struct {
	opts   ApprovalOptions
	policy *Policy
	log    *logger.Logger

	mu           sync.Mutex
	sessions     map[string]*sessionState
	pending      map[string]*pendingEntry
	pendingBySig map[string]string
	resolved     map[string]Decision
	permanent    map[string]PermanentEntry
	statePath    string
	seq          uint64
	audit        []ApprovalAuditEntry
	// denialCounted 记录「哪些审批请求已经被计入过拒绝计数」。
	//
	// 同一次人工拒绝会被观察到两次（Resolve 一次，等待方收到结果再一次），
	// 只该计一次 —— 否则 breaker_threshold=3 会在 2 次拒绝后就熔断。
	// key 是 session + "\x00" + 请求 ID。
	denialCounted map[string]struct{}
}

// approvalStateFile 是 approval_state.json 的磁盘格式。
type approvalStateFile struct {
	Version int                       `json:"version"`
	Entries map[string]PermanentEntry `json:"entries"`
}

// NewGate 创建审批门（默认状态文件位于 <instance>/data/approval_state.json）。
func NewGate(opts ApprovalOptions, policy *Policy) *Gate {
	return NewGateAtPath(opts, policy, "")
}

// NewGateAtPath 创建审批门并指定状态文件路径（测试用）。
func NewGateAtPath(opts ApprovalOptions, policy *Policy, statePath string) *Gate {
	opts = normalizeOptions(opts)
	if strings.TrimSpace(statePath) == "" {
		statePath = paths.Data("approval_state.json")
	}
	g := &Gate{
		opts:          opts,
		policy:        policy,
		log:           logger.Get("authz.approval"),
		sessions:      map[string]*sessionState{},
		pending:       map[string]*pendingEntry{},
		pendingBySig:  map[string]string{},
		resolved:      map[string]Decision{},
		permanent:     map[string]PermanentEntry{},
		denialCounted: map[string]struct{}{},
		statePath:     statePath,
	}
	g.loadState()
	return g
}

// normalizeOptions 为缺省参数补默认值。
func normalizeOptions(opts ApprovalOptions) ApprovalOptions {
	if opts.Mode == "" {
		opts.Mode = ModeAsk
	}
	if opts.BreakerThreshold == 0 {
		opts.BreakerThreshold = 3
	}
	if opts.BreakerCooldown <= 0 {
		opts.BreakerCooldown = 5 * time.Minute
	}
	return opts
}

// SetSmartJudge 注入守卫模型（对应 Hermes 的 smart approvals）。
func (g *Gate) SetSmartJudge(judge SmartJudge) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.opts.Smart = judge
}

// Mode 返回默认（全局）审批模式。
func (g *Gate) Mode() ApprovalMode { return g.opts.Mode }

// SessionMode 返回会话实际生效的模式（没有会话覆盖时回落到全局）。
func (g *Gate) SessionMode(session string) ApprovalMode {
	g.mu.Lock()
	defer g.mu.Unlock()
	if st, ok := g.sessions[session]; ok && st.mode != nil {
		return *st.mode
	}
	return g.opts.Mode
}

// SetSessionMode 设置会话级模式覆盖（仅内存，永不落盘）。
func (g *Gate) SetSessionMode(session string, mode ApprovalMode) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.sessionLocked(session)
	st.mode = &mode
	st.yolo = mode == ModeYolo
}

// SetSessionYolo 开关会话级 Yolo（对应 Hermes 的 /yolo）。
func (g *Gate) SetSessionYolo(session string, on bool) {
	if on {
		g.SetSessionMode(session, ModeYolo)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.sessionLocked(session)
	st.yolo = false
	ask := ModeAsk
	st.mode = &ask
}

// SessionYolo 返回会话是否处于 Yolo。
func (g *Gate) SessionYolo(session string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	st, ok := g.sessions[session]
	return ok && st.yolo
}

// ResetBreaker 显式解除会话熔断。
func (g *Gate) ResetBreaker(session string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.sessionLocked(session)
	st.denyMode = false
	st.denyUntil = time.Time{}
	st.denyReason = ""
	st.denials = 0
}

// DenialState 返回会话的拒绝计数与熔断状态（WebUI/测试用）。
func (g *Gate) DenialState(session string) (count int, tripped bool, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st, ok := g.sessions[session]
	if !ok {
		return 0, false, ""
	}
	g.expireBreakerLocked(st, time.Now())
	return st.denials, st.denyMode, st.denyReason
}

// Evaluate 执行纯策略判定（不阻塞、不提交人工请求）。
// needsHuman 为 true 表示该命令需要人工审批，调用方应使用 Submit/Wait。
func (g *Gate) Evaluate(session, tool, command string, risk CommandRisk) (Decision, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := time.Now()
	g.expireBreakerLocked(g.sessionLocked(session), now)

	// 1. 硬线：任何模式都拒绝。
	if risk.Level == RiskBlocked {
		d := Decision{Approved: false, Source: "hardline", Reason: "命令命中不可绕过的硬线规则：" + strings.Join(risk.Reasons, "；")}
		g.auditLocked(session, tool, command, risk, d)
		return d, false
	}

	// 1.5 用户级「永禁」规则（对应 Hermes 的 approvals.deny）。
	//
	// 刻意排在**永久允许列表与会话已批准之前** ⇒
	// 用户写下的「永远不许」不会被一条旧的 allowlist 条目、或一次历史批准绕过 ✓
	// （Hermes 的 approval_floors.py 也是这个次序：deny 早于 allowlist）。
	// 同时排在**模式判断之前** ⇒ Yolo / mode=off 也绕不过 ✓。
	if pattern, ok := g.matchDenyRuleLocked(command); ok {
		d := Decision{
			Approved: false,
			Source:   "user_deny",
			Reason:   "命令命中用户级禁止规则（" + pattern + "）；该规则不可被 Yolo / 已批准 / 永久允许列表绕过",
		}
		g.auditLocked(session, tool, command, risk, d)
		return d, false
	}

	sig := commandSignature(command)

	// 2. 永久允许列表 / 会话内已批准（允许层，先于模式）。
	if _, ok := g.permanent[sig]; ok {
		d := Decision{Approved: true, Source: "allowlist", Reason: "命中永久允许列表"}
		g.resetDenialsLocked(session)
		g.auditLocked(session, tool, command, risk, d)
		return d, false
	}
	if st := g.sessionLocked(session); st.approved != nil {
		if _, ok := st.approved[sig]; ok {
			d := Decision{Approved: true, Source: "session_approved", Reason: "本会话内已批准过同一命令"}
			g.resetDenialsLocked(session)
			g.auditLocked(session, tool, command, risk, d)
			return d, false
		}
	}

	// 3. 拒绝熔断（会话级 Deny）。
	st := g.sessionLocked(session)
	if st.denyMode {
		d := Decision{Approved: false, Source: "breaker", Reason: st.denyReason}
		g.auditLocked(session, tool, command, risk, d)
		return d, false
	}

	// 4. 安全命令：默认免审。
	level := risk.Level
	if level == RiskSafe && !g.opts.AutoApproveSafe {
		level = RiskNeedsApproval
	}
	if level == RiskSafe {
		d := Decision{Approved: true, Source: "safe", Reason: "命令判定为安全"}
		g.auditLocked(session, tool, command, risk, d)
		return d, false
	}

	// 5. 会话覆盖优先于全局模式（Yolo 是会话级动作）。
	mode := g.opts.Mode
	if st.mode != nil {
		mode = *st.mode
	}
	switch mode {
	case ModeYolo:
		d := Decision{Approved: true, Source: "yolo", Reason: "会话处于 Yolo 模式，自动放行非 Blocked 命令"}
		g.resetDenialsLocked(session)
		g.auditLocked(session, tool, command, risk, d)
		return d, false
	case ModeDeny:
		d := Decision{Approved: false, Source: "mode_deny", Reason: "审批模式为 Deny，非 Safe 命令一律拒绝"}
		g.auditLocked(session, tool, command, risk, d)
		return d, false
	case ModeAllowlist:
		d := Decision{Approved: false, Source: "mode_allowlist", Reason: "审批模式为 Allowlist，该命令不在永久允许列表中"}
		g.auditLocked(session, tool, command, risk, d)
		return d, false
	default: // ModeAsk
		return Decision{Approved: false, Source: "needs_human"}, true
	}
}

// ApproveCommand 是完整审批流程：分级 → 策略判定 → 守卫模型 → 人工（提交 + 等待）。
// 失败关闭：超时/无审批人一律拒绝，并在原因中给出请求 ID。
func (g *Gate) ApproveCommand(ctx context.Context, session, tool, command, workdir string) Decision {
	if session == "" {
		session = "default"
	}
	risk := ClassifyCommandIn(command, workdir)
	d, needsHuman := g.Evaluate(session, tool, command, risk)
	if !needsHuman {
		return d
	}

	// smartDenied 表示「守卫模型拒绝过，但因为有人在场而回落到人工审批」。
	smartDenied := false

	// 守卫模型（可选）：approve 放行，deny 计数并拒绝，escalate 交给人工。
	if g.opts.Smart != nil {
		verdict := g.opts.Smart.JudgeCommand(ctx, command, strings.Join(risk.Reasons, "；"))
		switch verdict.Verdict {
		case SmartApprove:
			d := Decision{Approved: true, Source: "smart", Reason: "守卫模型判定可放行" + suffixReason(verdict.Reason)}
			g.mu.Lock()
			g.resetDenialsLocked(session)
			g.auditLocked(session, tool, command, risk, d)
			g.mu.Unlock()
			return d
		case SmartDeny:
			// Hermes 的口径（`approval.py:792-821`）：**判官拒绝不是终审** ——
			// 有人工在场时回落人工（且只给**一次性**覆盖），
			// 没人应答才直接 BLOCKED ✓。
			//
			// Go 原先是「判官一拒绝就硬拒，且**不落待审批队列**」⇒
			// ①操作员在 WebUI 审批页里**看不到任何卡片**（盲）✗；
			// ②还会计入拒绝熔断 ⇒ 连续几次后整个会话被 denyMode 锁死 ✗
			//   （人工唯一的恢复手段是 `.human yolo on`）。
			//
			// 所以：**Ask 模式且有人在等** ⇒ 落人工（带「判官已拒绝」的提示）✓；
			// 无人应答（AskWait=0）或不在 Ask 模式 ⇒ 保持硬拒（失败关闭 ✓）。
			if g.opts.AskWait > 0 && g.SessionMode(session) == ModeAsk {
				smartDenied = true
				break // 跳出 switch ⇒ 继续走下面的人工审批流程 ✓
			}
			d := Decision{Approved: false, Source: "smart_denied", Reason: "守卫模型拒绝执行" + suffixReason(verdict.Reason)}
			g.mu.Lock()
			g.recordDenialLocked(session, tool, command, risk, d)
			g.auditLocked(session, tool, command, risk, d)
			g.mu.Unlock()
			return d
		default:
			// escalate：继续走人工审批。
		}
	}

	// 人工审批：提交请求并（按配置）等待。
	req := PendingRequest{
		Session:     session,
		Tool:        tool,
		Command:     command,
		Risk:        risk.Level.String(),
		Reasons:     risk.Reasons,
		SmartDenied: smartDenied,
	}
	if smartDenied {
		// 让操作员在卡片上看到「判官认为危险」这个前提 ✓
		req.Reasons = append(req.Reasons, "守卫模型判定该命令危险，已回落到人工审批")
	}
	id := g.Submit(req)
	wait := g.opts.AskWait
	if wait <= 0 {
		d := Decision{
			Approved:  false,
			Source:    "pending",
			RequestID: id,
			Reason: fmt.Sprintf("命令风险级别为 %s，需要人工审批（请求 %s）：请让操作员在 WebUI 审批页或聊天中回复“允许/拒绝”，然后重试。%s",
				risk.Level, id, strings.Join(risk.Reasons, "；")),
		}
		g.mu.Lock()
		g.recordDenialLocked(session, tool, command, risk, d)
		g.auditLocked(session, tool, command, risk, d)
		g.mu.Unlock()
		return d
	}
	if ctx == nil {
		ctx = context.Background()
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var err error
	d, err = g.Wait(wctx, id, wait)
	d.RequestID = id
	if err != nil {
		d = Decision{Approved: false, Source: "cancelled", RequestID: id, Reason: "等待人工审批被中断：" + err.Error()}
	}
	g.mu.Lock()
	if d.Approved {
		g.resetDenialsLocked(session)
	} else if g.markDenialCountedLocked(session, id) {
		g.recordDenialLocked(session, tool, command, risk, d)
	}
	// markDenialCountedLocked 返回 false 时：这条请求的拒绝已经被
	// Resolve 记过一次了 —— 同一次拒绝不重复计数（否则阈值 3 的
	// 熔断会在 2 次人工拒绝后就触发）。
	g.auditLocked(session, tool, command, risk, d)
	g.mu.Unlock()
	return d
}

func suffixReason(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return ""
	}
	return "：" + reason
}

// ---------------------------------------------------------------------------
// 待审批队列
// ---------------------------------------------------------------------------

// Submit 提交一条人工审批请求，返回请求 ID。同会话同命令去重。
func (g *Gate) Submit(req PendingRequest) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if strings.TrimSpace(req.Signature) == "" {
		req.Signature = commandSignature(req.Command)
	}
	sigKey := req.Session + "\x00" + req.Signature
	if id, ok := g.pendingBySig[sigKey]; ok {
		return id
	}
	g.seq++
	id := fmt.Sprintf("apr-%d-%s", g.seq, randomHex(4))
	req.ID = id
	req.CreatedAt = time.Now()
	entry := &pendingEntry{req: req, ch: make(chan Decision)}
	g.pending[id] = entry
	g.pendingBySig[sigKey] = id
	return id
}

// Resolve 处理一条待审批请求（approved=true 批准；remember=true 写入永久允许列表）。
func (g *Gate) Resolve(id string, approved, remember bool) bool {
	g.mu.Lock()
	entry, ok := g.pending[id]
	if !ok {
		g.mu.Unlock()
		return false
	}
	delete(g.pending, id)
	sigKey := entry.req.Session + "\x00" + entry.req.Signature
	if cur, exists := g.pendingBySig[sigKey]; exists && cur == id {
		delete(g.pendingBySig, sigKey)
	}

	d := Decision{Approved: approved, Source: "human", RequestID: id}
	risk := CommandRisk{Level: parseRiskLevel(entry.req.Risk), Reasons: entry.req.Reasons}
	if approved {
		d.Reason = "人工批准"
		// 判官拒绝过的请求：**只给一次性覆盖**，不写永久允许列表 ✓
		// （对应 Hermes approval.py:843、:855-861：smart_denied 时不给持久授权 ✓）。
		if entry.req.SmartDenied {
			remember = false
			d.Reason += "（守卫模型曾判定危险：仅本次放行，不写入永久允许列表）"
		}
		st := g.sessionLocked(entry.req.Session)
		if st.approved == nil {
			st.approved = map[string]struct{}{}
		}
		if len(st.approved) > 4096 {
			st.approved = map[string]struct{}{}
		}
		st.approved[entry.req.Signature] = struct{}{}
		g.resetDenialsLocked(entry.req.Session)
		if remember {
			if _, err := g.addPermanentLocked(entry.req.Command); err != nil {
				g.log.Warnf("写入永久允许列表失败: %v", err)
			} else {
				d.Reason += "（已加入永久允许列表）"
			}
		}
	} else {
		d.Reason = "人工拒绝"
		// 抢占「本请求尚未计入拒绝计数」的资格：等待方看到同一个拒绝结果时不再重复计数。
		g.markDenialCountedLocked(entry.req.Session, id)
		g.recordDenialLocked(entry.req.Session, entry.req.Tool, entry.req.Command, risk, d)
	}
	g.resolved[id] = d
	if len(g.resolved) > 512 {
		g.resolved = map[string]Decision{}
	}
	g.auditLocked(entry.req.Session, entry.req.Tool, entry.req.Command, risk, d)
	// 广播决议：关闭 channel 会唤醒**所有**等待方。
	// （往缓冲 channel 里写一个值只会唤醒一个 —— 另一个等待方会拿到
	//  零值 Decision，把「已批准」误判成「被拒绝」。）
	entry.decision = d
	entry.decided = true
	close(entry.ch)
	g.mu.Unlock()
	return true
}

// Wait 等待一条审批请求的决议。超时返回失败关闭的决定（请求仍留在队列）。
func (g *Gate) Wait(ctx context.Context, id string, timeout time.Duration) (Decision, error) {
	g.mu.Lock()
	entry, ok := g.pending[id]
	resolved, wasResolved := g.resolved[id]
	g.mu.Unlock()
	if !ok {
		if wasResolved {
			return resolved, nil
		}
		return Decision{}, fmt.Errorf("审批请求不存在或已失效: %s", id)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var timer *time.Timer
	var timeoutCh <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}
	select {
	case <-entry.ch:
		// channel 已关闭：读出广播的决议。
		g.mu.Lock()
		d := entry.decision
		decided := entry.decided
		g.mu.Unlock()
		if !decided {
			// 理论上不该发生：channel 关闭必然伴随决议写入。
			return Decision{Approved: false, Source: "cancelled", RequestID: id, Reason: "审批请求已结束但没有决议记录"}, nil
		}
		return d, nil
	case <-timeoutCh:
		return Decision{
			Approved:  false,
			Source:    "timeout",
			RequestID: id,
			Reason:    fmt.Sprintf("等待人工审批超时（%s）。请求 %s 仍在队列中，操作员可稍后在 WebUI 或聊天中回复“允许/拒绝”。", timeout, id),
		}, nil
	case <-ctx.Done():
		return Decision{Approved: false, Source: "cancelled", RequestID: id, Reason: "等待人工审批被取消"}, ctx.Err()
	}
}

// ListPending 返回所有待审批请求（WebUI 用）。
func (g *Gate) ListPending() []PendingRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]PendingRequest, 0, len(g.pending))
	for _, entry := range g.pending {
		out = append(out, entry.req)
	}
	return out
}

func parseRiskLevel(s string) RiskLevel {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "blocked":
		return RiskBlocked
	case "dangerous":
		return RiskDangerous
	case "needs_approval":
		return RiskNeedsApproval
	default:
		return RiskSafe
	}
}

// ---------------------------------------------------------------------------
// 永久允许列表
// ---------------------------------------------------------------------------

// commandSignature 生成命令签名：首 token + 规范化全文哈希前 12 位。
func commandSignature(command string) string {
	command = strings.TrimSpace(command)
	tokens, err := splitTokens(command)
	if err != nil || len(tokens) == 0 {
		return "raw:" + hashHex(command)[:12]
	}
	return commandName(tokens[0]) + ":" + hashHex(strings.Join(tokens, " "))[:12]
}

func hashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "0000"
	}
	return hex.EncodeToString(buf)
}

// AddPermanent 把一条命令加入永久允许列表并落盘。
func (g *Gate) AddPermanent(command string) (PermanentEntry, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.addPermanentLocked(command)
}

// addPermanentLocked 是 AddPermanent 的持锁版本。
func (g *Gate) addPermanentLocked(command string) (PermanentEntry, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return PermanentEntry{}, fmt.Errorf("命令不能为空")
	}
	tokens, err := splitTokens(command)
	if err != nil {
		return PermanentEntry{}, err
	}
	sig := commandSignature(command)
	entry := PermanentEntry{
		Signature:  sig,
		Command:    command,
		FirstToken: commandName(tokens[0]),
		CreatedAt:  time.Now(),
	}
	g.permanent[sig] = entry
	if err := g.saveStateLocked(); err != nil {
		delete(g.permanent, sig)
		return PermanentEntry{}, err
	}
	return entry, nil
}

// RemovePermanent 按签名移除永久允许条目。
func (g *Gate) RemovePermanent(signature string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	signature = strings.TrimSpace(signature)
	if signature == "" {
		return fmt.Errorf("签名不能为空")
	}
	if _, ok := g.permanent[signature]; !ok {
		return fmt.Errorf("条目不存在: %s", signature)
	}
	delete(g.permanent, signature)
	return g.saveStateLocked()
}

// ListPermanent 返回永久允许列表快照。
func (g *Gate) ListPermanent() []PermanentEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]PermanentEntry, 0, len(g.permanent))
	for _, entry := range g.permanent {
		out = append(out, entry)
	}
	return out
}

// loadState 读取 approval_state.json（不存在时保持空表）。
func (g *Gate) loadState() {
	data, err := os.ReadFile(g.statePath)
	if err != nil {
		if !os.IsNotExist(err) {
			g.log.Warnf("读取审批状态失败: %v", err)
		}
		return
	}
	var state approvalStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		g.log.Warnf("解析审批状态失败: %v", err)
		return
	}
	for sig, entry := range state.Entries {
		if strings.TrimSpace(entry.Signature) == "" {
			entry.Signature = sig
		}
		g.permanent[sig] = entry
	}
}

// saveStateLocked 原子写入 approval_state.json（0600）。
func (g *Gate) saveStateLocked() error {
	if err := paths.EnsureDir(filepath.Dir(g.statePath)); err != nil {
		return fmt.Errorf("创建审批状态目录失败: %w", err)
	}
	state := approvalStateFile{Version: 1, Entries: g.permanent}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化审批状态失败: %w", err)
	}
	temp := g.statePath + ".tmp"
	if err := os.WriteFile(temp, data, 0o600); err != nil {
		return fmt.Errorf("写入审批状态失败: %w", err)
	}
	_ = os.Remove(g.statePath) // Windows 上 Rename 不能覆盖已存在文件
	if err := os.Rename(temp, g.statePath); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("提交审批状态失败: %w", err)
	}
	_ = os.Chmod(g.statePath, 0o600)
	return nil
}

// ---------------------------------------------------------------------------
// 会话状态 / 熔断 / 审计
// ---------------------------------------------------------------------------

// sessionLocked 取得（或创建）会话状态；调用方持锁。
func (g *Gate) sessionLocked(session string) *sessionState {
	st, ok := g.sessions[session]
	if !ok {
		if len(g.sessions) > 256 {
			// 简单上限：清空最久未使用的会话（Go map 无顺序，直接整体清空更保守）。
			g.sessions = map[string]*sessionState{}
		}
		st = &sessionState{}
		g.sessions[session] = st
	}
	return st
}

// expireBreakerLocked 冷却到期后自动解除熔断；调用方持锁。
func (g *Gate) expireBreakerLocked(st *sessionState, now time.Time) {
	if st.denyMode && !st.denyUntil.IsZero() && !now.Before(st.denyUntil) {
		st.denyMode = false
		st.denyUntil = time.Time{}
		st.denyReason = ""
		st.denials = 0
	}
}

// recordDenialLocked 记录一次拒绝，达到阈值即触发熔断；调用方持锁。
func (g *Gate) recordDenialLocked(session, tool, command string, risk CommandRisk, d Decision) {
	st := g.sessionLocked(session)
	st.denials++
	if g.opts.BreakerThreshold > 0 && !st.denyMode && st.denials >= g.opts.BreakerThreshold {
		st.denyMode = true
		st.denyUntil = time.Now().Add(g.opts.BreakerCooldown)
		st.denyReason = fmt.Sprintf(
			"连续 %d 条命令被拒绝（最后一次：%s），触发拒绝熔断：本会话暂停执行非安全命令 %s；冷却结束后自动恢复，或由操作员显式重置。",
			st.denials, risk.Level, g.opts.BreakerCooldown)
		g.log.Warnf("审批熔断触发: session=%s 连续拒绝=%d 命令=%q", session, st.denials, command)
	}
}

// markDenialCountedLocked 抢占「这条请求尚未计入拒绝计数」的资格。
//
// 返回 true 表示调用方应当计数；false 表示这条请求的拒绝已经被
// 记过一次（例如操作员已经 Resolve 过），**不要重复计数**。
//
// 为什么需要：同一条审批请求可能被观察到多个拒绝事件——
//
//	操作员 Resolve(拒绝) → 等待方从 channel 收到拒绝 → 等待方也记一次
//
// 两个事件说的是**同一次拒绝**，只该计一次。否则配置里
// breaker_threshold = 3 实际会在 **2 次**人工拒绝后触发，
// 熔断比运维预期早一半。
//
// 记录放在 Gate 级 map 里而不是 pendingEntry 上：Resolve 会把 entry
// 从 pending 删掉，之后等待方再来查时 entry 已经不在了。
//
// 调用方持锁。
func (g *Gate) markDenialCountedLocked(session, id string) bool {
	key := session + "\x00" + id
	if g.denialCounted == nil {
		g.denialCounted = map[string]struct{}{}
	}
	if _, exists := g.denialCounted[key]; exists {
		return false
	}
	g.denialCounted[key] = struct{}{}
	// 有界：同一会话的拒绝计数条数不会很多，但请求 ID 会不断增长。
	// 超过上限就整体清空（保守做法：宁可多计一次，也不无限增长）。
	if len(g.denialCounted) > 1024 {
		g.denialCounted = map[string]struct{}{}
	}
	return true
}

// resetDenialsLocked 任意一次批准后清空连续拒绝计数；调用方持锁。
func (g *Gate) resetDenialsLocked(session string) {
	st := g.sessionLocked(session)
	st.denials = 0
	st.denyMode = false
	st.denyUntil = time.Time{}
	st.denyReason = ""
}

// auditLocked 记录审批审计（保留最近 500 条）并镜像到 Policy 审计；调用方持锁。
func (g *Gate) auditLocked(session, tool, command string, risk CommandRisk, d Decision) {
	entry := ApprovalAuditEntry{
		Time:     time.Now(),
		Session:  session,
		Tool:     tool,
		Command:  command,
		Risk:     risk.Level.String(),
		Approved: d.Approved,
		Source:   d.Source,
		Reason:   d.Reason,
	}
	g.audit = append(g.audit, entry)
	if len(g.audit) > 500 {
		g.audit = g.audit[len(g.audit)-500:]
	}
	if g.policy != nil {
		principal := Principal{Role: RoleOperator, Platform: "approval", UserID: session, SessionID: session}
		// 审批动作本身就是操作员行为，这里记录实际判定用的角色（RoleOperator）。
		g.policy.recordAudit(principal, "approval:"+tool, LevelAdmin, RoleOperator, d.Approved, d.Source+"："+d.Reason)
	}
}

// AuditSnapshot 返回审批审计快照（WebUI 用）。
func (g *Gate) AuditSnapshot() []ApprovalAuditEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]ApprovalAuditEntry, len(g.audit))
	copy(out, g.audit)
	return out
}

// ---------------------------------------------------------------------------
// 会话键：通过 context 传递会话（computer 工具无显式 session 参数）
// ---------------------------------------------------------------------------

type sessionKeyCtxKey struct{}

// WithSessionKey 把会话键放入 context，供命令执行链路做会话级审批。
func WithSessionKey(ctx context.Context, session string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionKeyCtxKey{}, session)
}

// SessionKeyFrom 从 context 取出会话键（不存在时返回空串）。
func SessionKeyFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(sessionKeyCtxKey{}).(string); ok {
		return v
	}
	return ""
}
