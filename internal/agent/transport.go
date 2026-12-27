// 本文件对应 Python 版 acp.py 的 ACPConnection.start / close 中的进程与流管理。
//
// Transport 是连接层唯一依赖的抽象：测试可以用内存管道实现，
// 生产环境用 StdioTransport 启动外部 ACP 程序。

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/safenv"
)

// Transport 是 ACP 的字节流传输，只需实现 Read/Write。
// 真实实现通常同时实现 io.Closer，Connection.Close 会按需调用。
type Transport interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
}

// CloseTransport 是可关闭的 Transport。
type CloseTransport interface {
	Transport
	Close() error
}

// TransportFactory 创建一条新的 ACP 传输；Service 用它实现崩溃重启。
type TransportFactory func(ctx context.Context) (Transport, error)

// EnvPassthrough 是 ACP 子进程的显式透传入口。
//
// 宿主环境里这个变量的值是一串环境变量名（逗号 / 分号 / 空白分隔），
// 这些变量会被原样带进 ACP 子进程。对应 Hermes 的 env_passthrough。
//
// 例：WZAI_AGENT_PASSTHROUGH="HTTP_PROXY,HTTPS_PROXY,NO_PROXY"
//
// ⚠️ 这与 internal/computer 的 WZAI_SANDBOX_PASSTHROUGH 是**两个不同的变量** ✓：
// 沙盒与 ACP 各用一个，不要混用。
// ⚠️ 名字含凭据特征的变量**不能**靠它透传（清洗第 1 步优先）；
// 要把某个凭据交给 ACP 程序，请在配置里显式写进 agent.env ✓（那条路永远保留 ✓）。
const EnvPassthrough = "WZAI_AGENT_PASSTHROUGH"

// passthroughEnvNames 解析显式透传名单（宿主环境里的 EnvPassthrough 变量）。
func passthroughEnvNames() []string {
	return safenv.SplitNames(os.Getenv(EnvPassthrough))
}

// PipeTransport 把任意 io.ReadWriteCloser（例如 net.Pipe）适配为 Transport。
type PipeTransport struct {
	rw io.ReadWriteCloser
}

// NewPipeTransport 创建管道传输。
func NewPipeTransport(rw io.ReadWriteCloser) *PipeTransport { return &PipeTransport{rw: rw} }

// Read 读取字节。
func (p *PipeTransport) Read(b []byte) (int, error) { return p.rw.Read(b) }

// Write 写入字节。
func (p *PipeTransport) Write(b []byte) (int, error) { return p.rw.Write(b) }

// Close 关闭底层流。
func (p *PipeTransport) Close() error { return p.rw.Close() }

// StdioTransport 是外部 ACP 子进程的 stdio 传输。
//
// 对应 Python 版 ACPConnection.start：可执行文件经 shutil.which 解析，
// 环境变量为当前环境加配置覆盖，stderr 单独收集最近若干行用于超时诊断。
type StdioTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	closeOnce sync.Once
	closeErr  error

	stderrMu    sync.Mutex
	stderrLines []string
	waitOnce    sync.Once
	waitErr     error
	// exited 在子进程退出后关闭（由等待子进程的那个 goroutine 负责）。
	exited chan struct{}
	// stderrDone 在 stderr 采集 goroutine 退出后关闭。
	stderrDone chan struct{}
	// tree 保存平台进程树句柄（Windows Job Object / POSIX 进程组）。
	tree *processTree
	pid  int
}

// ACP 子进程收尾的时间上限。
//
// 关键约束：**任何等待都有上限**。旧实现直接等子进程退出，
// 一旦 Kill 失败（子进程赖着不走），Close 就会把调用方永久卡住。
var (
	// acpCloseGrace 是关闭 stdin 后等待子进程**自己**退出的宽限窗口。
	acpCloseGrace = 1 * time.Second
	// acpCloseKillWait 是强杀之后等待子进程真正退出的上限。
	acpCloseKillWait = 2 * time.Second
)

// maxStderrLines 与 Python 版 deque(maxlen=20) 一致。
const maxStderrLines = 20

// StartStdioTransport 按配置启动 ACP 子进程。
//
// cfg.ACPCommand 是单个可执行程序（不是整段 shell 命令）；cfg.ACPArgs 逐项传入；
// cfg.ACPCwd 为空时使用 data/agent/workspace。未配置新字段时回退旧版
// Command/Args/WorkDir/Env，兼容既有配置。
func StartStdioTransport(cfg config.AgentConfig) (*StdioTransport, error) {
	command := strings.TrimSpace(cfg.ACPCommand)
	if command == "" {
		command = strings.TrimSpace(cfg.Command)
	}
	if command == "" {
		return nil, errors.New("未配置 ACP 启动程序（agent.acp_command）")
	}
	args := cfg.ACPArgs
	if len(args) == 0 {
		args = cfg.Args
	}
	workDir := strings.TrimSpace(cfg.ACPCwd)
	if workDir == "" {
		workDir = strings.TrimSpace(cfg.WorkDir)
	}
	env := cfg.ACPEnv
	if len(env) == 0 {
		env = cfg.Env
	}
	return startACPProcess(command, args, workDir, env)
}

// Read 读取子进程 stdout。
func (t *StdioTransport) Read(p []byte) (int, error) { return t.stdout.Read(p) }

// Write 写入子进程 stdin。
func (t *StdioTransport) Write(p []byte) (int, error) { return t.stdin.Write(p) }

// CloseStdin 只关闭子进程 stdin（不执行进程树清理），供 Connection.close(timeout)
// 在等待服务端请求任务前先打断潜在写背压并向子进程发送 EOF。
func (t *StdioTransport) CloseStdin() {
	if t.stdin != nil {
		_ = t.stdin.Close()
	}
}

// Close 关闭 stdin 并有界地终止子进程及其进程树，对应 Python 版 close(timeout=1)。
//
// 幂等：重复调用只执行一次收尾，后续调用返回同一个结果。
func (t *StdioTransport) Close() error {
	return t.CloseWithTimeout(acpCloseGrace)
}

// CloseWithTimeout 按给定超时执行有界收尾，对应 Python ACPConnection.close(timeout)。
// timeout 是调用方传入的关闭预算；各阶段按 Python 语义取 min/max 夹逼。
func (t *StdioTransport) CloseWithTimeout(timeout time.Duration) error {
	t.closeOnce.Do(func() {
		t.closeErr = t.closeBounded(timeout)
	})
	return t.closeErr
}

func clampCloseWait(timeout, minWait, maxWait time.Duration) time.Duration {
	if timeout < minWait {
		return minWait
	}
	if timeout > maxWait {
		return maxWait
	}
	return timeout
}

func (t *StdioTransport) hasExited() bool {
	if t.exited == nil {
		return true
	}
	select {
	case <-t.exited:
		return true
	default:
		return false
	}
}

// closeBounded 对应 Python ACPConnection.close(timeout) 子进程部分的收尾时序：
//  1. 关闭 stdin 并向子进程发送 EOF；
//  2. 若子进程仍存活，限时等待 timeout；
//  3. 平台进程树清理（Windows Job Object TerminateJobObject + CloseHandle，
//     失败回退 taskkill /T /F；POSIX killpg SIGTERM → 等待/宽限 → SIGKILL，
//     killpg 失败或父进程仍存活时回退 terminate → 等待 → kill）；
//  4. 再限时等待子进程退出 max(timeout, 2s)；
//  5. 关闭管道并限时等待 stderr 采集 goroutine（对应取消 _reader/_stderr 任务）；
//  6. 仍未确认退出则返回错误（Python: RuntimeError ACP 子进程退出未确认）。
func (t *StdioTransport) closeBounded(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = acpCloseGrace
	}
	// 1. 先关 stdin：给对端优雅退出的机会。
	t.CloseStdin()
	// 2. 若子进程仍存活，在 timeout 内等待它自行退出。
	if !t.hasExited() {
		t.waitExit(timeout)
	}
	// 3. 进程树清理（无论父进程是否已提前退出，都要清理残留后代）。
	pid := t.pid
	if pid == 0 && t.cmd != nil && t.cmd.Process != nil {
		pid = t.cmd.Process.Pid
	}
	var proc *os.Process
	if t.cmd != nil {
		proc = t.cmd.Process
	}
	if t.tree != nil {
		t.tree.cleanupProcess(proc, t.hasExited, t.waitExit, timeout)
	} else if proc != nil {
		_ = proc.Kill()
	}
	// 4. 再限时等待子进程退出确认。
	t.waitExit(maxDuration(timeout, 2*time.Second))
	// 5. 关闭管道并限时等待 stderr 采集 goroutine 退出。
	t.closePipes()
	if t.stderrDone != nil {
		select {
		case <-t.stderrDone:
		case <-time.After(clampCloseWait(timeout, 200*time.Millisecond, time.Second)):
		}
	}
	// 6. 仍未退出则报错，避免调用方误以为进程树已清理完成。
	if !t.hasExited() {
		if pid > 0 {
			return fmt.Errorf("ACP 子进程退出未确认: pid=%d", pid)
		}
		return errors.New("ACP 子进程退出未确认")
	}
	if acpCloseKillWait < 0 {
		logger.Get("agent").Debugf("ACP transport 已关闭: pid=%d", pid)
	}
	return nil
}

// waitExit 在给定时间内等待子进程退出，返回它是否已经退出。
func (t *StdioTransport) waitExit(timeout time.Duration) bool {
	if t.exited == nil {
		return true
	}
	if timeout <= 0 {
		return t.hasExited()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-t.exited:
		return true
	case <-timer.C:
		return false
	}
}

// closePipes 关闭 stdout/stderr 管道（重复关闭无害）。
func (t *StdioTransport) closePipes() {
	if t.stdout != nil {
		_ = t.stdout.Close()
	}
	if t.stderr != nil {
		_ = t.stderr.Close()
	}
}

// StderrTail 返回最近收集的 stderr 行。
func (t *StdioTransport) StderrTail() []string {
	t.stderrMu.Lock()
	defer t.stderrMu.Unlock()
	out := make([]string, len(t.stderrLines))
	copy(out, t.stderrLines)
	return out
}

// collectStderr 持续读取 stderr，按 v1.5.0 规则丢弃超限整行、脱敏并保留最近
// maxStderrLines 行。
func (t *StdioTransport) collectStderr() {
	collectStderrStream(t.stderr, t.recordStderrLine, t.recordOversizedStderrLine)
}

func (t *StdioTransport) recordStderrLine(raw []byte) {
	text := strings.TrimRightFunc(string(raw), unicode.IsSpace)
	text = SanitizeACPStderr(text, "")
	t.appendStderrLine(text)
}

func (t *StdioTransport) recordOversizedStderrLine() {
	t.appendStderrLine(oversizedStderrLineNotice)
}

func (t *StdioTransport) appendStderrLine(text string) {
	if text == "" {
		return
	}
	t.stderrMu.Lock()
	if len(t.stderrLines) == maxStderrLines {
		t.stderrLines = t.stderrLines[1:]
	}
	t.stderrLines = append(t.stderrLines, text)
	t.stderrMu.Unlock()
	logger.Get("agent").Warnf("ACP stderr: %s", text)
}

const oversizedStderrLineNotice = "[redacted stderr line: oversized line discarded]"

// mergeEnv 组合当前进程环境与配置覆盖，对应 Python 版 {**os.environ, **env}。
func mergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	index := make(map[string]int, len(base))
	out := append([]string(nil), base...)
	for i, item := range out {
		if eq := strings.IndexByte(item, '='); eq >= 0 {
			index[strings.ToUpper(item[:eq])] = i
		}
	}
	for key, value := range extra {
		entry := key + "=" + value
		if i, ok := index[strings.ToUpper(key)]; ok {
			out[i] = entry
		} else {
			out = append(out, entry)
		}
	}
	return out
}
