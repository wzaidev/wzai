// 容错版 MCP stdio 传输。
//
// 对应 Python 版 src/mcp_module/stdio_filter.py。
//
// MCP stdio 协议规定 stdout 仅承载 JSON-RPC 消息（规范：
// https://modelcontextprotocol.io/specification/server/transports#stdio），
// 但部分第三方服务器（如 moegirl-wiki-mcp 等 npm 包）会把启动横幅打到 stdout，
// 污染协议流。这里在分帧层先按 JSON 起始符做廉价预筛：
//   - 空行、非 '{'/'[' 开头的行 → 记录告警后丢弃；
//   - 解析失败的行 → 记录告警后丢弃；
//
// 不向上层注入异常，保证 initialize 握手可以继续。
package mcp

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// stdioLog 是 stdio 传输的日志器。
var stdioLog = logger.Get("mcp.stdio")

// maxGarbagePreview 与 Python 版 _MAX_GARBAGE_PREVIEW 一致。
const maxGarbagePreview = 200

const (
	// stdioExitGrace 是关闭 stdin 后等待子进程自行退出的宽限时间。
	stdioExitGrace = 500 * time.Millisecond
	// stdioExitTimeout 是强制终止后等待子进程退出的兜底超时。
	stdioExitTimeout = 5 * time.Second
)

// StdioHandle 表示一个已启动的 stdio MCP 子进程及其管道。
type StdioHandle struct {
	cmd      *exec.Cmd
	Stdin    io.WriteCloser
	Stdout   io.ReadCloser
	stderr   *stderrFilter
	mu       sync.Mutex
	waitCh   chan struct{}
	waitErr  error
	closed   bool
	closeErr error
}

// StartStdioProcess 启动 MCP stdio 子进程。
//
// 对应 Python 版 stdio_client 的进程创建部分。
func StartStdioProcess(command string, args []string, env map[string]string) (*StdioHandle, error) {
	if command == "" {
		return nil, fmt.Errorf("stdio 服务器缺少 command 配置")
	}
	cmd := exec.Command(command, args...)
	// 默认环境透传 + 配置覆盖（对应 get_default_environment() + server.env）。
	cmd.Env = buildEnv(env)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 stdin 管道失败: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		// 启动失败时必须回收已创建的管道，避免文件句柄泄漏。
		_ = stdin.Close()
		return nil, fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("创建 stderr 管道失败: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderrPipe.Close()
		return nil, fmt.Errorf("启动 MCP 进程 %s 失败: %w", command, err)
	}

	h := &StdioHandle{
		cmd:    cmd,
		Stdin:  stdin,
		Stdout: stdout,
		stderr: newStderrFilter(command, stderrPipe),
		waitCh: make(chan struct{}),
	}
	go func() {
		h.mu.Lock()
		h.waitErr = cmd.Wait()
		h.mu.Unlock()
		close(h.waitCh)
	}()
	return h, nil
}

// Wait 等待子进程退出。
func (h *StdioHandle) Wait() error {
	<-h.waitCh
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.waitErr
}

// Close 关闭管道并终止子进程。可重复调用。
func (h *StdioHandle) Close() error {
	h.mu.Lock()
	if h.closed {
		err := h.closeErr
		h.mu.Unlock()
		return err
	}
	h.closed = true
	h.mu.Unlock()

	var firstErr error
	if h.Stdin != nil {
		if err := h.Stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}
	if h.Stdout != nil {
		if err := h.Stdout.Close(); err != nil && !errors.Is(err, os.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}

	// 先给子进程一点时间自行退出（stdin 已收到 EOF），避免无谓强杀。
	select {
	case <-h.waitCh:
		h.mu.Lock()
		h.closeErr = firstErr
		h.mu.Unlock()
		return firstErr
	case <-time.After(stdioExitGrace):
	}

	if h.cmd != nil && h.cmd.Process != nil {
		// 进程可能已经退出，此时 Kill 会返回“进程已结束”，属于正常情况。
		if err := h.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			stdioLog.Warnf("终止 MCP 子进程失败: %v", err)
		}
	}
	// 等待子进程退出以确保不会留下僵尸进程；
	// 兜底超时后由后台 Wait 协程继续回收，避免 Close 无限阻塞。
	select {
	case <-h.waitCh:
	case <-time.After(stdioExitTimeout):
		stdioLog.Warnf("等待 MCP 子进程退出超时，后台协程将继续回收")
	}

	h.mu.Lock()
	h.closeErr = firstErr
	h.mu.Unlock()
	return firstErr
}

// PID 返回子进程 ID（未启动时返回 0）。
func (h *StdioHandle) PID() int {
	if h.cmd != nil && h.cmd.Process != nil {
		return h.cmd.Process.Pid
	}
	return 0
}

// buildEnv 组合当前进程环境与配置覆盖。
func buildEnv(extra map[string]string) []string {
	base := os.Environ()
	if len(extra) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(extra))
	out = append(out, base...)
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

// stderrFilter 把子进程 stderr 透传到日志，并识别协议违规噪声行。
type stderrFilter struct {
	command string
	r       io.Reader
}

func newStderrFilter(command string, r io.Reader) *stderrFilter {
	f := &stderrFilter{command: command, r: r}
	go f.pump()
	return f
}

func (f *stderrFilter) pump() {
	buf := make([]byte, 4096)
	for {
		n, err := f.r.Read(buf)
		if n > 0 {
			// MCP 服务器写到 stderr 的日志属于正常行为，原样转发。
			stdioLog.Infof("子进程输出(%s): %s", f.command, previewText(string(buf[:n])))
		}
		if err != nil {
			return
		}
	}
}

// previewText 截断噪声文本，对应 Python 版 _MAX_GARBAGE_PREVIEW。
func previewText(s string) string {
	if len(s) <= maxGarbagePreview {
		return s
	}
	return s[:maxGarbagePreview] + "...(截断)"
}

// TolerantStdoutReader 包装子进程 stdout，丢弃协议违规的非 JSON 行。
//
// 对应 Python 版 tolerant_stdio_client 的 stdout_reader。
type TolerantStdoutReader struct {
	r      io.Reader
	warned int
}

// NewTolerantStdoutReader 创建容错 stdout 读取器。
func NewTolerantStdoutReader(r io.Reader) *TolerantStdoutReader {
	return &TolerantStdoutReader{r: r}
}

// Read 透传底层读取。分帧过滤在 Conn.readLoop 中按行完成，
// 因此这里只需保证不会因为半行 JSON 崩溃。
func (t *TolerantStdoutReader) Read(p []byte) (int, error) { return t.r.Read(p) }
