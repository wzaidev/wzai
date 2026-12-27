package computer

import (
	"fmt"
	"strings"
)

// maxAllowlistNesting 限制 shell 载体的递归层数，避免异常嵌套消耗栈。
const maxAllowlistNesting = 8

// validateAllowlistedCommand 校验非空 allowlist 下的实际命令入口。
//
// 允许列表不是“最外层进程名白名单”：cmd/powershell/sh 的 -c 只是把另一段
// 命令藏进参数，必须递归校验。为规避不同 shell 对拼接、转义和引号的差异，
// 该模式只接受单命令，拒绝管道、串联、重定向和命令替换。
func validateAllowlistedCommand(command string, tokens []string, denylist, allowlist []string, depth int) error {
	if depth >= maxAllowlistNesting {
		return fmt.Errorf("%w: 允许列表命令嵌套超过 %d 层", ErrCommandDenied, maxAllowlistNesting)
	}
	if hasAllowlistShellOperator(command) {
		return fmt.Errorf("%w: 允许列表模式只接受单条命令，不允许 shell 串联、重定向或命令替换", ErrCommandDenied)
	}

	allowed := make(map[string]struct{}, len(allowlist))
	for _, item := range allowlist {
		if name := normalizeCommandToken(item); name != "" {
			allowed[name] = struct{}{}
		}
	}
	name := normalizeCommandToken(tokens[0])
	if _, ok := allowed[name]; !ok {
		return fmt.Errorf("%w: 命令 %q 不在允许列表中", ErrCommandDenied, tokens[0])
	}
	if flag := interpreterInlineCodeOption(name, tokens[1:]); flag != "" {
		return fmt.Errorf("%w: allowlist 模式不接受解释器内联代码参数 %q，请使用可审查的脚本文件", ErrCommandDenied, flag)
	}

	nested, ok, err := nestedCarrierCommand(tokens)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if err := validateCommand(nested, denylist, allowlist, depth+1); err != nil {
		return fmt.Errorf("%w: 嵌套命令未通过允许列表: %v", ErrCommandDenied, err)
	}
	return nil
}

// interpreterInlineCodeOption 返回已知解释器的内联代码选项（没有则空串）。
//
// shell 的 -c 可以由 nestedCarrierCommand 递归分析；Python/Node/Perl/Ruby/
// PHP/Lua/Rscript/expect/awk/osascript 的内联程序/语句则是任意代码，不能按命令入口递归
// 验证，因此在 allowlist 模式整体拒绝。awk 例外地允许 -f/--file 脚本模式；
// 其他解释器只扫描选项区：遇到脚本路径或 -- 后停止，脚本自己的
// -c/-e/-r 参数不受影响。
func interpreterInlineCodeOption(name string, args []string) string {
	switch name {
	case "awk", "gawk", "mawk", "nawk":
		return awkInlineCodeOption(args)
	case "osascript":
		return osascriptInlineCodeOption(args)
	}

	var inlineFlags []string
	switch {
	case name == "python", name == "pythonw", name == "py", strings.HasPrefix(name, "python2"), strings.HasPrefix(name, "python3"):
		inlineFlags = []string{"-c"}
	case name == "node", name == "nodejs":
		inlineFlags = []string{"-e", "--eval", "-p", "--print"}
	case name == "perl", name == "ruby", name == "lua":
		// Perl -E 与 -e 都会执行内联源码；统一小写后由 -e 同时覆盖。
		inlineFlags = []string{"-e"}
	case name == "php":
		inlineFlags = []string{"-r"}
	case name == "rscript":
		inlineFlags = []string{"-e"}
	case name == "expect":
		inlineFlags = []string{"-c"}
	default:
		return ""
	}
	for _, arg := range args {
		if arg == "--" || !strings.HasPrefix(arg, "-") {
			return ""
		}
		lowered := strings.ToLower(arg)
		for _, flag := range inlineFlags {
			if lowered == flag || strings.HasPrefix(lowered, flag+"=") {
				return flag
			}
			// 单字符选项可直接附着源码，如 Python -cCODE、Node -eCODE、
			// PHP -rCODE；长选项 --eval=CODE 已由上一分支覆盖。
			if len(flag) == 2 && strings.HasPrefix(lowered, flag) {
				return flag
			}
		}
	}
	return ""
}

// awkInlineCodeOption 校验 awk/gawk/mawk/nawk 的程序来源。
//
// awk 的程序不只是 -e 参数：最常见的是位置参数。因此 allowlist 模式只接受
// -f/--file 指定的脚本文件；-f - 从标准输入取程序不可审查，同样拒绝。
// 遇到第一个输入文件后停止选项扫描，后续参数属于数据文件。
func awkInlineCodeOption(args []string) string {
	hasProgramFile := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		lowered := strings.ToLower(arg)
		switch {
		case lowered == "-e" || lowered == "--source" || strings.HasPrefix(lowered, "-e="):
			return "-e"
		case lowered == "-f" || lowered == "--file":
			if i+1 >= len(args) || args[i+1] == "-" {
				return lowered
			}
			hasProgramFile = true
			i++
			continue
		case lowered == "--file=-" || lowered == "-f-":
			return lowered
		case strings.HasPrefix(lowered, "--file="):
			hasProgramFile = true
			continue
		case strings.HasPrefix(lowered, "-f"):
			hasProgramFile = true
			continue
		case lowered == "-v" || lowered == "--assign":
			if lowered == "-v" {
				i++
			}
			continue
		case arg == "--":
			if !hasProgramFile && i+1 < len(args) {
				return "awk 程序"
			}
			if hasProgramFile {
				return ""
			}
			return "--file"
		case strings.HasPrefix(arg, "-"):
			continue
		default:
			if hasProgramFile {
				return ""
			}
			return "awk 程序"
		}
	}
	if hasProgramFile {
		return ""
	}
	// --version/--help/-V 不执行用户程序；没有 -f 时仍可自描述。
	for _, arg := range args {
		switch strings.ToLower(arg) {
		case "--version", "--help", "-V":
			return ""
		}
	}
	return "--file"
}

// osascriptInlineCodeOption 拒绝 osascript 的 -e 内联语句。
// -l 要消费一个语言值，必须跳过，否则 -l JavaScript -e ... 会在脚本名前停下。
func osascriptInlineCodeOption(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-l" {
			i++
			continue
		}
		if arg == "--" || !strings.HasPrefix(arg, "-") {
			return ""
		}
		lowered := strings.ToLower(arg)
		if lowered == "-e" || strings.HasPrefix(lowered, "-e=") || strings.HasPrefix(lowered, "-e") {
			return "-e"
		}
	}
	return ""
}

// nestedCarrierCommand 提取 shell 载体实际执行的命令文本。
// ok=false 表示当前命令不是支持的载体；载体缺少/损坏负载时 fail closed。
func nestedCarrierCommand(tokens []string) (nested string, ok bool, err error) {
	if len(tokens) == 0 {
		return "", false, nil
	}
	name := normalizeCommandToken(tokens[0])
	joinPayload := func(index int) (string, bool, error) {
		if index >= len(tokens) {
			return "", true, fmt.Errorf("%w: shell 载体缺少待执行命令", ErrCommandDenied)
		}
		payload := strings.TrimSpace(strings.Join(tokens[index:], " "))
		if payload == "" {
			return "", true, fmt.Errorf("%w: shell 载体缺少待执行命令", ErrCommandDenied)
		}
		return payload, true, nil
	}

	switch name {
	case "cmd":
		for i := 1; i < len(tokens); i++ {
			switch strings.ToLower(tokens[i]) {
			case "/c", "/k", "-c", "-k":
				return joinPayload(i + 1)
			}
		}
	case "sh", "bash", "zsh", "dash", "ksh":
		for i := 1; i < len(tokens); i++ {
			if tokens[i] == "-c" {
				return joinPayload(i + 1)
			}
		}
	case "powershell", "pwsh":
		for i := 1; i < len(tokens); i++ {
			flag := strings.ToLower(strings.TrimLeft(tokens[i], "-/"))
			switch flag {
			case "command", "c":
				return joinPayload(i + 1)
			case "encodedcommand", "enc", "e":
				if i+1 >= len(tokens) {
					return "", true, fmt.Errorf("%w: PowerShell 编码命令缺少负载", ErrCommandDenied)
				}
				decoded, valid := decodePowerShellCommand(tokens[i+1])
				if !valid || strings.TrimSpace(decoded) == "" {
					return "", true, fmt.Errorf("%w: PowerShell 编码命令无法解码", ErrCommandDenied)
				}
				return decoded, true, nil
			}
		}
	}
	return "", false, nil
}

// hasAllowlistShellOperator 检测使命令不再是“单命令”的操作符。
//
// 双引号中的普通标点是字面量；但 $ 与反引号仍会展开，必须拒绝。
// 单引号在不同 shell 中语义不一致（cmd 不把它当引号），其中的操作符也
// 一律拒绝。载体参数会在下一层重新扫描，因此外层引号不能隐藏嵌套串联。
func hasAllowlistShellOperator(command string) bool {
	var quote rune
	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		if ch == '\\' && quote == '"' {
			// 只跳过双引号内被转义的字符。双引号外不跳过：cmd 并不把
			// 反斜杠当转义符，跳过会让 \\& 之类形式绕过操作符检测。
			i++
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
				continue
			}
			if quote == '\'' && isAllowlistControlRune(ch) {
				return true
			}
			if quote == '"' && (ch == '$' || ch == '`') {
				return true
			}
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
			continue
		case '$':
			if i+1 < len(runes) && runes[i+1] == '(' {
				return true
			}
			continue
		}
		if isAllowlistControlRune(ch) {
			return true
		}
	}
	return quote != 0
}

func isAllowlistControlRune(ch rune) bool {
	switch ch {
	case '\n', '\r', ';', '&', '|', '<', '>', '`':
		return true
	default:
		return false
	}
}
