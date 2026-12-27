// 本文件对应 Python 版 src/computer/actions.py 的“执行前校验”职责：
// Python 版校验图形动作 schema；Go 版改为校验命令本身——破坏性命令禁止，
// 并支持可配置的允许列表。
package computer

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// ErrCommandDenied 表示命令被安全策略拒绝。
var ErrCommandDenied = errors.New("命令被拒绝执行")

// DefaultDenylist 是默认禁止执行的命令名（按命令片段精确匹配，大小写不敏感）。
// 覆盖 Python 版通过 Windows Sandbox 隔离掉的破坏性操作。
var DefaultDenylist = []string{
	"rm", "rmdir", "del", "rd", "erase",
	"format", "mkfs", "dd", "diskpart", "cipher", "vssadmin", "bcdedit",
	"shutdown", "restart", "taskkill", "kill", "pkill",
	"remove-item", "ri",
}

// commandSeparators 是 shell 常见的命令分隔字符。
//
// 引号内的复合片段（例如 cmd /c "del x"）会按这些字符再次拆分，
// 避免整段命令因为被引号包裹而绕过禁止列表。
const commandSeparators = " \t\r\n;|&`$()<>"

// executableExtensions 是可执行文件常见扩展名，禁止列表匹配时会忽略这些扩展名
// （例如 del.exe 与 del 视为同一个命令）。
var executableExtensions = []string{".exe", ".com", ".bat", ".cmd", ".ps1", ".sh"}

// splitCommand 将命令字符串分词，支持成对的单/双引号。
func splitCommand(command string) ([]string, error) {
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
		return nil, fmt.Errorf("%w: 命令引号未闭合", ErrCommandDenied)
	}
	if inToken {
		tokens = append(tokens, current.String())
	}
	return tokens, nil
}

// commandFragments 把一个 token 拆成更细的命令片段。
//
// 引号内的复合命令会被进一步拆分，例如 "del foo.txt" → ["del", "foo.txt"]。
func commandFragments(token string) []string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return nil
	}
	parts := strings.FieldsFunc(trimmed, func(r rune) bool {
		return strings.ContainsRune(commandSeparators, r)
	})
	if len(parts) == 0 {
		return []string{trimmed}
	}
	return parts
}

// normalizeCommandToken 归一化命令片段：去引号、只保留文件名、忽略可执行扩展名。
func normalizeCommandToken(token string) string {
	trimmed := strings.TrimSpace(token)
	trimmed = strings.Trim(trimmed, "\"'")
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndexAny(trimmed, `/\`); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	lowered := strings.ToLower(trimmed)
	for _, ext := range executableExtensions {
		if strings.HasSuffix(lowered, ext) {
			return strings.TrimSuffix(lowered, ext)
		}
	}
	return lowered
}

// ValidateCommand 校验命令是否允许执行：
//   - 任意命令片段命中禁止列表即拒绝（覆盖 cmd /c "del ..." 这类嵌套调用）；
//   - PowerShell 编码命令解码后同样参与禁止列表校验；
//   - 非空允许列表要求每层命令入口都显式允许，并拒绝 shell 串联/替换。
func ValidateCommand(command string, denylist, allowlist []string) error {
	return validateCommand(command, denylist, allowlist, 0)
}

func validateCommand(command string, denylist, allowlist []string, depth int) error {
	tokens, err := splitCommand(command)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return errors.New("命令不能为空")
	}
	denied := make(map[string]struct{}, len(denylist))
	for _, item := range denylist {
		key := normalizeCommandToken(item)
		if key == "" {
			continue
		}
		denied[key] = struct{}{}
	}
	for _, token := range tokens {
		for _, fragment := range commandFragments(token) {
			key := normalizeCommandToken(fragment)
			if key == "" {
				continue
			}
			if _, bad := denied[key]; bad {
				return fmt.Errorf("%w: 命令包含被禁止的操作 %q", ErrCommandDenied, fragment)
			}
		}
	}
	if err := checkEncodedCommand(tokens, denied); err != nil {
		return err
	}
	if len(allowlist) > 0 {
		if err := validateAllowlistedCommand(command, tokens, denylist, allowlist, depth); err != nil {
			return err
		}
	}
	return nil
}

// checkEncodedCommand 校验 PowerShell 的 -EncodedCommand 参数。
//
// 编码后的命令若包含被禁止的操作，同样拒绝执行。
func checkEncodedCommand(tokens []string, denied map[string]struct{}) error {
	if len(tokens) == 0 {
		return nil
	}
	switch normalizeCommandToken(tokens[0]) {
	case "powershell", "pwsh":
	default:
		return nil
	}
	for i := 0; i+1 < len(tokens); i++ {
		flag := strings.ToLower(strings.TrimLeft(tokens[i], "-/"))
		switch flag {
		case "encodedcommand", "enc", "e":
		default:
			continue
		}
		decoded, ok := decodePowerShellCommand(tokens[i+1])
		if !ok {
			continue
		}
		for _, fragment := range commandFragments(decoded) {
			key := normalizeCommandToken(fragment)
			if key == "" {
				continue
			}
			if _, bad := denied[key]; bad {
				return fmt.Errorf("%w: 编码命令包含被禁止的操作 %q", ErrCommandDenied, fragment)
			}
		}
	}
	return nil
}

// decodePowerShellCommand 解码 PowerShell 的 Base64 命令参数。
func decodePowerShellCommand(value string) (string, bool) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil || len(raw) == 0 {
		return "", false
	}
	// PowerShell 使用 UTF-16LE 编码命令文本。
	if len(raw)%2 == 0 {
		var sb strings.Builder
		utf16 := true
		for i := 0; i < len(raw); i += 2 {
			if raw[i+1] != 0 {
				utf16 = false
				break
			}
			sb.WriteByte(raw[i])
		}
		if utf16 {
			return sb.String(), true
		}
	}
	return string(raw), true
}
