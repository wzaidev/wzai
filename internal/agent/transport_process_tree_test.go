package agent

// 本文件覆盖 MaiBot v1.5.0 src/agent/acp.py 进程树清理与 close(timeout) 收尾时序：
//   - 启动真实测试子进程（再派生一个孙进程并让孙进程持有 stdout/stderr 管道）；
//   - Windows 预期挂载 Job Object，POSIX 预期建立独立进程组；
//   - transport.CloseWithTimeout(timeout) 在超时后清理整棵进程树，父/孙进程都退出；
//   - Connection.CloseWithTimeout(timeout) 限时关闭并确认进程退出；
//   - Connection.Close 取消正在等待的权限审批服务端任务并限时返回。

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

func TestACPProcessTreeHelperProcess(t *testing.T) {
	mode := os.Getenv("WZAI_ACP_HELPER_MODE")
	if mode == "" {
		t.Skip("helper process only")
	}
	switch mode {
	case "spawn":
		if selfFile := os.Getenv("WZAI_ACP_SELF_PID_FILE"); selfFile != "" {
			_ = os.WriteFile(selfFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
		}
		child := exec.Command(os.Args[0], "-test.run=^TestACPProcessTreeHelperProcess$")
		child.Env = helperEnvWith(map[string]string{
			"WZAI_ACP_HELPER_MODE":    "child",
			"WZAI_ACP_SELF_PID_FILE":  "",
			"WZAI_ACP_CHILD_PID_FILE": os.Getenv("WZAI_ACP_CHILD_PID_FILE"),
		})
		// 孙进程继承 stdout/stderr 管道，模拟残留 MCP 后代进程占住管道。
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		if childFile := os.Getenv("WZAI_ACP_CHILD_PID_FILE"); childFile != "" {
			_ = os.WriteFile(childFile, []byte(strconv.Itoa(child.Process.Pid)), 0o644)
		}
	case "block":
		if selfFile := os.Getenv("WZAI_ACP_SELF_PID_FILE"); selfFile != "" {
			_ = os.WriteFile(selfFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
		}
	case "child":
		// 孙进程：不写父进程 PID 文件，保持存活直到被进程树清理杀死。
	}
	for {
		time.Sleep(30 * time.Second)
	}
}

func helperEnvWith(updates map[string]string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(updates))
	seen := make(map[string]bool, len(updates))
	for _, entry := range base {
		eq := strings.IndexByte(entry, '=')
		if eq < 0 {
			continue
		}
		key := entry[:eq]
		if _, ok := updates[key]; ok {
			if !seen[key] {
				seen[key] = true
				out = append(out, key+"="+updates[key])
			}
			continue
		}
		out = append(out, entry)
	}
	for key, value := range updates {
		if !seen[key] {
			out = append(out, key+"="+value)
		}
	}
	return out
}

func startACPHelperTransport(t *testing.T, mode string, extraEnv map[string]string) (*StdioTransport, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	selfFile := filepath.Join(dir, "self.pid")
	childFile := filepath.Join(dir, "child.pid")
	env := map[string]string{
		"WZAI_ACP_HELPER_MODE":    mode,
		"WZAI_ACP_SELF_PID_FILE":  selfFile,
		"WZAI_ACP_CHILD_PID_FILE": childFile,
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	cfg := config.DefaultAgentConfig()
	cfg.ACPCommand = os.Args[0]
	cfg.ACPArgs = []string{"-test.run=^TestACPProcessTreeHelperProcess$"}
	cfg.ACPCwd = dir
	cfg.ACPEnv = env
	transport, err := StartStdioTransport(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = transport.Close() })
	return transport, selfFile, childFile, dir
}

func waitPIDFile(t *testing.T, path string) int {
	t.Helper()
	var pid int
	waitUntil(t, 5*time.Second, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		parsed, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
		if convErr != nil || parsed <= 0 {
			return false
		}
		pid = parsed
		return true
	}, "等待 PID 文件超时: "+path)
	return pid
}

func waitProcessesDead(t *testing.T, timeout time.Duration, pids ...int) {
	t.Helper()
	waitUntil(t, timeout, func() bool {
		for _, pid := range pids {
			if processAlive(pid) {
				return false
			}
		}
		return true
	}, "进程树清理后仍有进程存活")
}

func TestACPTransportProcessTreeCleanup(t *testing.T) {
	transport, selfFile, childFile, _ := startACPHelperTransport(t, "spawn", nil)
	selfPID := waitPIDFile(t, selfFile)
	childPID := waitPIDFile(t, childFile)
	require.Equal(t, selfPID, transport.cmd.Process.Pid)
	require.NotEqual(t, selfPID, childPID)
	require.True(t, processAlive(selfPID), "父进程应存活")
	require.True(t, processAlive(childPID), "孙进程应存活")

	if runtime.GOOS == "windows" {
		require.True(t, transport.tree.hasJobObject(), "Windows 子进程应已绑定 Job Object")
	} else {
		require.Equal(t, selfPID, transport.tree.processGroupID(), "POSIX 应建立以子进程 PID 为 pgid 的进程组")
	}

	start := time.Now()
	require.NoError(t, transport.CloseWithTimeout(250*time.Millisecond))
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 4*time.Second, "close(timeout) 必须在有界时间内返回，实际 %s", elapsed)

	waitProcessesDead(t, 3*time.Second, selfPID, childPID)
	// 幂等：重复关闭立即返回同一结果。
	start = time.Now()
	require.NoError(t, transport.Close())
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestConnectionCloseWithTimeoutBoundedAndClosesProcess(t *testing.T) {
	transport, selfFile, _, _ := startACPHelperTransport(t, "block", nil)
	selfPID := waitPIDFile(t, selfFile)
	require.True(t, processAlive(selfPID))

	conn := NewConnection(transport, ConnectionOptions{Timeout: 5 * time.Second})
	start := time.Now()
	require.NoError(t, conn.CloseWithTimeout(150*time.Millisecond))
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 3*time.Second, "Connection.close(timeout) 应在有界时间返回，实际 %s", elapsed)
	waitProcessesDead(t, 3*time.Second, selfPID)
	select {
	case <-conn.Done():
	default:
		t.Fatal("关闭后连接应处于失败/结束状态")
	}
	select {
	case <-conn.readDone:
	case <-time.After(time.Second):
		t.Fatal("关闭后读取协程应退出")
	}
}

func TestConnectionCloseCancelsServerPermissionTask(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	conn, server := newPermissionClientPair(t, ConnectionOptions{
		PermissionHandler: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		},
	})
	server.requestPermission(t, 71, "call-close-cancel")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("权限处理任务未开始")
	}
	start := time.Now()
	require.NoError(t, conn.CloseWithTimeout(200*time.Millisecond))
	assert.Less(t, time.Since(start), 2*time.Second)
	select {
	case <-canceled:
	default:
		t.Fatal("关闭应取消正在等待的权限处理任务 context")
	}
	// 关闭后的会话不应再成功写入。
	_, err := conn.Request(context.Background(), "ping", map[string]any{})
	require.Error(t, err)
}
