// Package safepaths 提供「受保护路径」的清单与匹配逻辑
// （对应 Hermes tools/file_tools_write_guards.py:147-177）。
//
// 背景：受保护路径（SSH 授权、AWS 凭据、git 配置、shell rc、Windows hosts 与注册表 hives…）
// 一旦被写坏，损失远大于“写错了一个工作目录里的文件” ——
// 有的甚至等于把机器交出去了。
//
// 判定口径：按**明确的敏感文件/目录**逐条列，**不按前缀一刀切**
// （整个家目录都禁掉的话，正常的工作目录也没法写了）。
//
// 条目写法：
//   - `~` / `~/...`：相对用户家目录；
//   - 相对路径：同样相对用户家目录（例如 `.bashrc`）；
//   - 绝对路径：直接使用；
//   - `**/` 前缀：在任意位置匹配（例如 `**/.git/config`）。
//
// 每个条目保护**该路径本身及其下的全部内容**。
//
// 使用方：
//   - internal/computer：沙盒 write_file 的写前检查；
//   - internal/authz：命令里重定向目标的检查（shell 也能往这些路径写）。
package safepaths

import (
	"os"
	"path/filepath"
	"strings"
)

// DefaultProtectedPaths 是内置的受保护路径清单。
//
// 只列“明确敏感”的东西，不列整个家目录。
var DefaultProtectedPaths = []string{
	// —— 家目录下的凭据 ——
	"~/.ssh",             // SSH 私钥 / authorized_keys / config
	"~/.aws",             // AWS 凭据
	"~/.azure",           // Azure CLI 凭据
	"~/.config/gcloud",   // Google Cloud CLI 凭据
	"~/.config/gh",       // GitHub CLI 凭据
	"~/.gnupg",           // GPG 密钥
	"~/.docker",          // Docker registry 凭据
	"~/.kube",            // kubeconfig
	"~/.npmrc",           // npm token
	"~/.pypirc",          // PyPI token
	"~/.netrc",           // curl / wget 凭据
	"~/.gitconfig",       // git 凭据
	"~/.git-credentials", // git 凭据（store 模式）
	"~/.pgpass",          // PostgreSQL 凭据
	// —— shell 启动脚本：改掉它们等于改掉用户机器的行为 ——
	"~/.bashrc", "~/.bash_profile", "~/.profile", "~/.zshrc", "~/.zprofile",
	// —— 任意仓库里的 git 配置（可能写着凭据）——
	"**/.git/config",
	// —— **受保护的「指令文件」**（Hermes 同款 ✓
	//   reference/hermes-agent-main/tools/file_tools_write_guards.py:192 的
	//   `_PROTECTED_INSTRUCTION_BASENAMES` ✓ ✓）
	//
	// ⚠️ **为什么单列这一类** ✓：这些文件是模型的「**行为说明书**」✓ ⇒
	// ⇒ **一次提示注入 ⇒ 让模型改写它 ⇒ 后续轮次就按被改过的规则走** ✗✗ ⇒
	// ⇒ ⇒ **这是一个可被注入利用的持久化面** ✗✗✗ ⇒ ⇒ **必须挡住** ✓✓。
	//
	// ⚠️ **口径**：我们比 Hermes **更严** ✓ —— Hermes 是「**要求人工批准**」✓（可放行 ✓），
	// ⇒ 我们是「**默认拒绝**」✓ ⇒ ⇒ **要放行必须显式把它加进 `computer.unprotected_paths`** ✓✓
	// ⇒ ⇒ **逃生口是有的** ✓（不必硬编码成不可解除 ✓ ✓）。
	"**/agents.md",
	"**/claude.md",
	"**/soul.md",
	"**/.cursorrules",
	// —— Windows 关键文件 ——
	`C:\Windows\System32\drivers\etc\hosts`,
	`C:\Windows\System32\config\SAM`,
	`C:\Windows\System32\config\SECURITY`,
	`C:\Windows\System32\config\SYSTEM`,
}

// rule 是一条解析后的受保护路径规则。
type rule struct {
	pattern  string // 原始条目（用于报错提示）
	abs      string // 绝对路径（家目录展开后）
	anywhere bool   // 是否按“任意位置”匹配（**/ 前缀）
	rel      string // anywhere 规则用的相对尾部
}

// resolveEntry 把一条清单条目解析成规则；无法解析时返回 false。
func resolveEntry(entry string) (rule, bool) {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" || trimmed == "~" {
		// 裸 "~" 会把整个家目录都保护掉 —— 那会让正常的工作目录也写不了。
		return rule{}, false
	}
	result := rule{pattern: trimmed}
	rest := trimmed
	if strings.HasPrefix(rest, "**/") {
		result.anywhere = true
		rest = strings.TrimPrefix(rest, "**/")
		result.rel = filepath.ToSlash(filepath.Clean(rest))
		return result, true
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return rule{}, false
	}
	switch {
	case strings.HasPrefix(rest, "~"):
		rest = filepath.Join(home, strings.TrimLeft(rest, "~\\/"))
	case filepath.IsAbs(rest):
		rest = filepath.Clean(rest)
	default:
		rest = filepath.Join(home, rest)
	}
	result.abs = filepath.Clean(rest)
	return result, true
}

// matches 判断目标路径是否落在该规则下（路径本身或其子内容）。
func (r rule) matches(target string) bool {
	normTarget := normalizeSlashes(target)
	if r.anywhere {
		normRule := strings.ToLower(r.rel)
		lowerTarget := strings.ToLower(normTarget)
		return lowerTarget == normRule || strings.HasSuffix(lowerTarget, "/"+normRule)
	}
	normRule := normalizeSlashes(r.abs)
	lowerTarget := strings.ToLower(normTarget)
	lowerRule := strings.ToLower(normRule)
	return lowerTarget == lowerRule || strings.HasPrefix(lowerTarget, lowerRule+"/")
}

// normalizeSlashes 把路径分隔符统一成 /，便于跨平台做后缀匹配。
func normalizeSlashes(path string) string {
	return strings.ReplaceAll(path, "\\", "/")
}

// effective 计算生效的受保护清单：内置清单 + 用户追加 - 用户移除。
//
// 用户的追加/移除条目都按“条目文本”精确匹配内置清单（忽略大小写与首尾空白）。
func effective(extra, removed []string) []rule {
	disabled := make(map[string]struct{}, len(removed))
	for _, item := range removed {
		disabled[strings.ToLower(strings.TrimSpace(item))] = struct{}{}
	}
	entries := make([]string, 0, len(DefaultProtectedPaths)+len(extra))
	entries = append(entries, DefaultProtectedPaths...)
	entries = append(entries, extra...)

	rules := make([]rule, 0, len(entries))
	for _, entry := range entries {
		if _, skip := disabled[strings.ToLower(strings.TrimSpace(entry))]; skip {
			continue
		}
		parsed, ok := resolveEntry(entry)
		if !ok {
			continue
		}
		rules = append(rules, parsed)
	}
	return rules
}

// Match 判断 target 是否命中生效的受保护路径清单，返回命中的条目文本（未命中返回空串）。
//
// extra / removed 是用户配置的追加 / 移除条目
// （internal/computer 的 Service.ProtectedPaths / Service.UnprotectedPaths 同义）。
func Match(target string, extra, removed []string) string {
	if strings.TrimSpace(target) == "" {
		return ""
	}
	for _, item := range effective(extra, removed) {
		if item.matches(target) {
			return item.pattern
		}
	}
	return ""
}
