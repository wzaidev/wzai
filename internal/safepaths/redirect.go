package safepaths

import (
	"os"
	"path/filepath"
	"strings"
)

// RedirectTargets 解析命令行里的**重定向目标**（只取目标，不取命令）。
//
// 支持的重定向写法：`>` `>>` `&>` `>|`，可带文件描述符前缀（如 `2>` `2>>`）✓；
// `~` 会展开成家目录 ✓（否则 `~/.ssh/authorized_keys` 匹配不上 ✓）。
//
// ⚠️ **不做完整 shell 解析** —— 引号嵌套、转义、命令替换是另一个工程 ✗。
// 遇到引号 / 反引号 / 反斜杠时**整体放弃解析并返回空** ✓：
// 宁可漏判（不拦）也不要误判（把普通命令当成往凭据文件写）✓。
//
// 明确解析不了的情形（返回空 ⇒ 不拦）：
//   - 命令里出现引号、反引号或反斜杠（`echo "x" > out.txt` ✗）；
//   - 重定向目标本身带引号（`> "out file.txt"` ✗）；
//   - 目标写在别处、需要理解 shell 语法才能定位的情况 ✗。
func RedirectTargets(command string) []string {
	if strings.ContainsAny(command, "\"'`\\") {
		return nil
	}
	fields := strings.Fields(command)
	var targets []string
	for i := 0; i < len(fields); i++ {
		field := fields[i]
		idx := redirectOperatorIndex(field)
		if idx < 0 {
			continue
		}
		rest := field[idx:]
		target := rest[redirectOperatorLength(rest):]
		if target == "" {
			// `> file` 形式：目标是下一个词。
			if i+1 >= len(fields) {
				continue
			}
			i++
			target = fields[i]
		}
		target = strings.TrimSpace(target)
		if target == "" || strings.HasPrefix(target, "&") {
			// `2>&1` 这类描述符复制不是路径。
			continue
		}
		targets = append(targets, expandTilde(target))
	}
	return targets
}

// redirectOperatorIndex 返回词内重定向操作符的起始下标；没有则 -1。
func redirectOperatorIndex(field string) int {
	start := 0
	for start < len(field) && field[start] >= '0' && field[start] <= '9' {
		start++
	}
	rest := field[start:]
	if strings.HasPrefix(rest, ">>") || strings.HasPrefix(rest, "&>") ||
		strings.HasPrefix(rest, ">|") || strings.HasPrefix(rest, ">") {
		return start
	}
	return -1
}

// redirectOperatorLength 返回操作符本身的长度。
func redirectOperatorLength(rest string) int {
	switch {
	case strings.HasPrefix(rest, ">>"), strings.HasPrefix(rest, "&>"), strings.HasPrefix(rest, ">|"):
		return 2
	case strings.HasPrefix(rest, ">"):
		return 1
	}
	return 0
}

// expandTilde 把 ~ / ~/... 展开成家目录路径；不是 ~ 开头就原样返回。
func expandTilde(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, `~\`) {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, path[2:])
}
