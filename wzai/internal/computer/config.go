// 本文件对应 Python 版 src/computer/config.py：
// Shell 名称到可执行文件的映射，以及 Go 配置未覆盖的默认值。
package computer

import (
	"strings"
	"time"
)

// DefaultWorkDir 是默认沙盒根目录（相对实例根目录），对应 Go 配置 work_dir 默认值。
const DefaultWorkDir = "data/computer"

// defaultTimeout 是命令默认超时，对应 Go 配置 timeout_seconds 默认 60 秒。
const defaultTimeout = 60 * time.Second

// maxToolFileBytes 是 read_file/write_file 工具的单文件上限（1 MiB）。
const maxToolFileBytes = 1 << 20

// read_file 的分段读取参数（**照抄 Hermes 的数值** ✓）：
//
//   - 行数上限 2000 ✓（Hermes 的 DEFAULT_MAX_LINES=2000 ✓、schema 的 maximum=2000 ✓）；
//   - 字符预算 100000 ✓（Hermes 的 _DEFAULT_MAX_READ_CHARS=100_000 ✓ ——
//     注意不是 100*1024 ✗，不要自己发明数值 ✓）。
//
// Hermes 的注释说明了为什么按**字符**而不是 token 计：“model-agnostic, so
// characters proxy tokens: 100K chars is ~25-35K tokens” ✓。
const (
	readDefaultLimit = 2000
	readMaxLimit     = 2000
	readMaxChars     = 100_000
)

// readMaxLineLength 是**单行**字符上限（Hermes 的 DEFAULT_MAX_LINE_LENGTH=2000 ✓）。
//
// 超长的行整行截断，尾部加 lineTruncatedMarker ✓（Hermes 同款 ✓：
// file_operations.py 的 `line[:max_line_length] + '... [truncated]'` ✓ ✓）。
// 标记放在**行尾** ✓ —— 行首是更值钱的位置 ✓（读者/模型先看行首 ✓）。
//
// 两层是**先后**关系 ✓：先按单行上限压 ✓，再由整文件字符预算决定还留多少行 ✓ ✓。
const (
	readMaxLineLength   = 2000
	lineTruncatedMarker = "... [truncated]"
)

// maxSymlinkDepth 限制路径解析时允许跟随的符号链接 / 目录联接嵌套层数。
const maxSymlinkDepth = 8

// maxOutputBytes 是 stdout/stderr 的单流保留上限，超出部分被截断（可被测试覆盖）。
var maxOutputBytes = 64 << 10

// resolveShell 把配置中的 shell 名称映射为 (可执行文件, 固定参数)。
// 返回空名称表示“直接执行”：按分词结果启动进程，隔离性最好。
func resolveShell(shell string) (string, []string) {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "", "direct":
		return "", nil
	case "cmd", "cmd.exe":
		return "cmd", []string{"/c"}
	case "powershell", "powershell.exe":
		return "powershell", []string{"-NoProfile", "-NonInteractive", "-Command"}
	case "pwsh", "pwsh.exe":
		return "pwsh", []string{"-NoProfile", "-NonInteractive", "-Command"}
	case "sh":
		return "sh", []string{"-c"}
	case "bash":
		return "bash", []string{"-c"}
	default:
		// 未知 shell 按 POSIX -c 语义尝试，失败时由调用方得到启动错误。
		return shell, []string{"-c"}
	}
}
