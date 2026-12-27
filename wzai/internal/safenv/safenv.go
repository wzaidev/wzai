// Package safenv 提供子进程环境的清洗规则（对应 Hermes tools/code_execution_env.py）。
//
// 背景：子进程如果继承宿主的**全部**环境变量，模型只要执行一条 `env` 就能把
// API key、数据库 DSN、Webhook 地址等凭据读出来 ——
// 文件边界守住了，凭据边界却没守住。
//
// 清洗规则（顺序与 Hermes 一致）：
//  1. 名字含凭据特征的变量**一律剔除**（显式透传也不能豁免）；
//  2. 显式透传名单里的变量保留（名单是**变量名**，值取自宿主环境）；
//  3. 安全前缀名单（PATH/HOME/TEMP/…）保留；
//  4. 平台必需名单（Windows 的 SYSTEMROOT/COMSPEC/PATHEXT/…）保留；
//  5. 精确白名单（WZAI_INSTANCE_DIR / WZAI_RESOURCE_DIR）保留。
//
// 其余变量全部丢弃：宁可子进程少看见一点环境，也不要把凭据端出去。
//
// 使用方：
//   - internal/computer：沙盒命令的子进程（透传入口 WZAI_SANDBOX_PASSTHROUGH）；
//   - internal/agent：ACP 外部 Agent 子进程（透传入口 WZAI_AGENT_PASSTHROUGH）。
package safenv

import (
	"os"
	"runtime"
	"sort"
	"strings"
)

// safeEnvPrefixes 是允许透传的环境变量名前缀（大小写不敏感）。
//
// "PASS" 刻意不在凭据特征表里：它会误伤 BYPASS_CACHE / COMPASS_DIR / PASSENGER_HOST，
// 而 PASSWORD / PASSWD 已经覆盖真正的凭据（与 Hermes 的注释一致）。
var safeEnvPrefixes = []string{
	"PATH", "HOME", "USER", "LANG", "LC_", "TERM", "TMPDIR", "TMP", "TEMP", "SHELL",
	"LOGNAME", "XDG_", "PYTHONPATH", "VIRTUAL_ENV", "CONDA",
}

// secretEnvSubstrings 是凭据类变量名的判定依据：名字里含任意一个即剔除。
//
// 与 Hermes 的 _SECRET_SUBSTRINGS 一致。APIKEY 单独列出是因为
// “API_KEY” 能被 KEY 命中，但 “APIKEY” 这种写法命中不到。
var secretEnvSubstrings = []string{
	"KEY", "TOKEN", "SECRET", "PASSWORD", "CREDENTIAL", "PASSWD", "AUTH", "DSN",
	"WEBHOOK", "CREDS", "BEARER", "APIKEY", "COOKIE",
}

// windowsEssentialEnvVars 是 Windows 上进程存活必需的变量：
// 缺了它们 CRT 本身就会失败（socket 报 WinError 10106、subprocess 找不到 cmd.exe）。
// 都是系统路径类变量，不含凭据。
var windowsEssentialEnvVars = map[string]struct{}{
	"SYSTEMROOT": {}, "SYSTEMDRIVE": {}, "WINDIR": {}, "COMSPEC": {}, "PATHEXT": {}, "OS": {},
	"PROCESSOR_ARCHITECTURE": {}, "NUMBER_OF_PROCESSORS": {}, "PUBLIC": {}, "ALLUSERSPROFILE": {},
	"PROGRAMDATA": {}, "PROGRAMFILES": {}, "PROGRAMFILES(X86)": {}, "PROGRAMW6432": {},
	"APPDATA": {}, "LOCALAPPDATA": {}, "USERPROFILE": {}, "USERDOMAIN": {}, "USERNAME": {},
	"HOMEDRIVE": {}, "HOMEPATH": {}, "COMPUTERNAME": {},
}

// exactPassthroughEnvVars 是允许透传的精确 WZAI_* 变量名。
//
// 宽泛的 "WZAI_" 前缀**不**安全：它会漏出不含凭据特征的配置变量
// （与 Hermes 拒绝宽泛 "HERMES_" 前缀的理由一致）。
var exactPassthroughEnvVars = map[string]struct{}{
	"WZAI_INSTANCE_DIR": {},
	"WZAI_RESOURCE_DIR": {},
}

// Scrub 按“秘密剔除 + 安全白名单”的口径清洗子进程环境。
//
// base 是宿主环境（通常来自 EnvironMap()）；
// passthrough 是**显式透传**的环境变量名列表（值取自 base）。
//
// 返回 "KEY=VALUE" 形式的列表，可直接赋给 exec.Cmd.Env；
// 结果按名字排序，保证同一份输入总是得到同一份输出（便于复现与测试）。
//
// 注意：凭据特征的名字**不能**靠 passthrough 豁免（第 1 步优先）。
// 需要把某个凭据交给子进程时，请走“配置里显式写键值对”那条路
// （那是配置作者的明确意图，与这里的“按名字透传宿主环境”不是一回事）。
func Scrub(base map[string]string, passthrough []string) []string {
	allowed := make(map[string]struct{}, len(passthrough))
	for _, name := range passthrough {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		allowed[strings.ToUpper(name)] = struct{}{}
	}
	out := make([]string, 0, len(base))
	for name, value := range base {
		if IsSecretEnvName(name) {
			// 第 1 步：凭据类名字一律剔除，显式透传也不能豁免。
			continue
		}
		_, explicitlyPassed := allowed[strings.ToUpper(name)]
		if !explicitlyPassed &&
			!hasSafeEnvPrefix(name) &&
			!isEssentialEnvName(name) &&
			!isExactPassthroughEnvName(name) {
			continue
		}
		out = append(out, name+"="+value)
	}
	sort.Strings(out)
	return out
}

// EnvironMap 把当前进程环境解析成 map。
func EnvironMap() map[string]string {
	base := make(map[string]string)
	for _, kv := range os.Environ() {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			base[kv[:idx]] = kv[idx+1:]
		}
	}
	return base
}

// IsSecretEnvName 判断变量名是否含凭据特征。
func IsSecretEnvName(name string) bool {
	upper := strings.ToUpper(name)
	for _, marker := range secretEnvSubstrings {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

// hasSafeEnvPrefix 判断变量名是否命中安全前缀名单。
func hasSafeEnvPrefix(name string) bool {
	upper := strings.ToUpper(name)
	for _, prefix := range safeEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// isEssentialEnvName 判断变量名是否属于平台必需名单。
//
// 当前只有 Windows 有必需名单：缺 SYSTEMROOT / COMSPEC 时子进程根本起不来。
func isEssentialEnvName(name string) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	_, ok := windowsEssentialEnvVars[strings.ToUpper(name)]
	return ok
}

// isExactPassthroughEnvName 判断变量名是否在精确白名单里。
func isExactPassthroughEnvName(name string) bool {
	_, ok := exactPassthroughEnvVars[strings.ToUpper(name)]
	return ok
}

// SplitNames 解析“逗号 / 分号 / 空白分隔”的变量名列表。
//
// 供各调用方解析自己的透传入口（WZAI_SANDBOX_PASSTHROUGH / WZAI_AGENT_PASSTHROUGH）。
func SplitNames(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
}
