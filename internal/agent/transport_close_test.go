// 本文件覆盖 ACP stdio 子进程的**有界收尾**（对应 internal/agent/transport.go 的 Close）。
//
// 背景：旧实现是“关 stdin → 直接 Kill → 无限期等子进程退出”。
// 一旦 Kill 失败（子进程赖着不走），Close 就会把调用方（Service.Stop / Connection.Close）
// 永久卡住。现在改成：关 stdin → 有界等待 → Kill → 有界等待，全程不等无界。
package agent

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// startTransport 启动一个真实的 ACP stdio 子进程（测试用）。
func startTransport(t *testing.T, command string, args ...string) *StdioTransport {
	t.Helper()
	cfg := config.AgentConfig{
		Enabled:        true,
		Command:        command,
		Args:           args,
		WorkDir:        t.TempDir(),
		TimeoutSeconds: 5,
	}
	transport, err := StartStdioTransport(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = transport.Close() })
	return transport
}

// exitingChildCommand 返回一条“立刻退出”的子进程命令。
func exitingChildCommand() (string, []string) {
	if runtime.GOOS == "windows" {
		return "cmd", []string{"/c", "exit", "0"}
	}
	return "true", nil
}

// longLivedChildCommand 返回一条“会一直跑”的子进程命令。
//
// 刻意用 10 秒而不是 30 秒：夹具**有界**，
// 即使 Close 失效也不会在机器上留下长期占资源的进程。
//
// 另外**直接**跑 ping/sleep 而不是再套一层 shell：
// 套 shell 会多出一个孙进程（cmd.exe → ping.exe），
// 杀掉父进程后孙进程还占着工作目录，临时目录清理会失败。
func longLivedChildCommand() (string, []string) {
	if runtime.GOOS == "windows" {
		return "ping", []string{"-n", "10", "127.0.0.1"}
	}
	return "sleep", []string{"10"}
}

// processAlive 判断进程是否还活着。
func processAlive(pid int) bool {
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/NH", "/FO", "CSV").Output()
		if err != nil {
			// 查不到就当作已经不在了。
			return false
		}
		return strings.Contains(string(out), "\""+strconv.Itoa(pid)+"\"")
	}
	// POSIX：信号 0 只做存在性检查，不会真的发信号。
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// TestACPTransportCloseIsBoundedAndIdempotent 验证 Close **有界**且**幂等**：
//   - 子进程立刻退出时，Close 必须很快返回（绝不能无限期等子进程退出）；
//   - 重复调用 Close 不 panic、不再等一遍、结果一致。
func TestACPTransportCloseIsBoundedAndIdempotent(t *testing.T) {
	command, args := exitingChildCommand()
	transport := startTransport(t, command, args...)

	start := time.Now()
	err := transport.Close()
	elapsed := time.Since(start)
	require.NoError(t, err, "正常收尾不应报错")
	require.Less(t, elapsed, 5*time.Second, "Close 必须有界返回，实际耗时 %s", elapsed)

	// 幂等：第二次调用不应 panic，也不应再等一遍。
	start = time.Now()
	second := transport.Close()
	require.NoError(t, second, "重复 Close 应返回同样的结果")
	require.Less(t, time.Since(start), 5*time.Second, "重复 Close 也必须有界")
}

// TestACPTransportCloseTerminatesTheChild 验证 Close 会真的把子进程收掉：
// 起了个会一直跑的子进程，Close 之后它必须已经消失。
func TestACPTransportCloseTerminatesTheChild(t *testing.T) {
	command, args := longLivedChildCommand()
	transport := startTransport(t, command, args...)

	pid := transport.cmd.Process.Pid
	require.NotZero(t, pid, "应拿到子进程 PID")
	require.True(t, processAlive(pid), "夹具子进程应已启动")

	start := time.Now()
	require.NoError(t, transport.Close(), "正常收尾不应报错")
	require.Less(t, time.Since(start), 5*time.Second,
		"Close 必须有界返回（强杀路径也不能无限期等子进程退出）")

	// 子进程必须已经退出（Wait 返回即代表进程已结束并被回收）。
	select {
	case <-transport.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("Close 返回后子进程仍未退出")
	}

	// 给操作系统一点回收时间（tasklist 可能有毫秒级延迟）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && processAlive(pid) {
		time.Sleep(50 * time.Millisecond)
	}
	assert.False(t, processAlive(pid), "Close 之后子进程应已消失（pid %d 仍在）", pid)
}
