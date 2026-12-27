// 本文件是 MCP 包的加固回归测试，覆盖：
//   - 连接关闭后 pending 表清理与重复关闭；
//   - 超长 JSON-RPC 帧被丢弃且不会卡死连接；
//   - 服务端慢请求不阻塞读取循环（响应仍能及时投递）；
//   - 通知处理器注册的并发安全；
//   - 分页游标异常（重复游标 / 非法 nextCursor）；
//   - HTTP 响应体上限与 SSE 帧 ID 关联；
//   - Manager 重建连接时关闭旧连接、清理陈旧注册表；
//   - 建连超时的正确识别。
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// longRunningCommand 返回一个「一直活着、直到 stdin 关闭才退出」的命令，用于验证进程回收。
//
// ⚠️ 这里**刻意不用 `ping -n 30` / `sleep 30`**：
// 那些进程**不读 stdin**，所以连接关闭、stdin 收到 EOF 时它们**不会退出**，
// 只能靠 Kill 分支回收 —— 而 Kill 之后的 `cmd.Wait()` 在 `-race` 下偶尔要等满 30s
// （进程自己的存活时间）。实测：这两个用例单独跑 0.5s，混在全套里 29.3s，跑 4 次里 3 次慢。
//
// 换成**读 stdin 到 EOF** 的命令后：连接一关、stdin 一 EOF，进程**自己就退了**
// （这正是我们要验证的行为），关闭路径走 500ms 宽限期就结束 ——
// 既保住了覆盖，又不再有时快时慢。
func longRunningCommand() (string, []string) {
	if runtime.GOOS == "windows" {
		// findstr "^" 匹配每一行：它会一直读 stdin 直到 EOF。
		return "cmd", []string{"/c", "findstr", "^"}
	}
	// cat 读到 stdin EOF 才退出。
	return "cat", nil
}

// TestConnCloseClearsPendingRequests 验证连接关闭后等待中的请求被唤醒且 pending 表清空。
func TestConnCloseClearsPendingRequests(t *testing.T) {
	pipes := newPipePair()
	conn := NewConn(pipes.clientRead, pipes.clientWrite)

	errCh := make(chan error, 1)
	go func() {
		_, err := conn.Call(context.Background(), MethodPing, nil)
		errCh <- err
	}()

	require.Eventually(t, func() bool {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return len(conn.pending) == 1
	}, 3*time.Second, 5*time.Millisecond, "请求应进入 pending 表")

	require.NoError(t, conn.Close())

	select {
	case err := <-errCh:
		require.Error(t, err, "连接关闭后等待中的请求必须返回错误")
	case <-time.After(3 * time.Second):
		t.Fatal("连接关闭后等待中的请求未返回")
	}

	conn.mu.Lock()
	pendingCount := len(conn.pending)
	conn.mu.Unlock()
	assert.Equal(t, 0, pendingCount, "连接关闭后 pending 表必须清空")
}

// TestConnCloseIsIdempotent 验证连接可重复关闭且不返回错误。
func TestConnCloseIsIdempotent(t *testing.T) {
	pipes := newPipePair()
	conn := NewConn(pipes.clientRead, pipes.clientWrite)

	require.NoError(t, conn.Close())
	require.NoError(t, conn.Close(), "重复关闭连接不应返回错误")
}

// TestConnCallTimeoutRemovesPending 验证请求超时后 pending 条目被清理。
func TestConnCallTimeoutRemovesPending(t *testing.T) {
	pipes := newPipePair()
	conn := NewConn(pipes.clientRead, pipes.clientWrite)
	t.Cleanup(func() { _ = conn.Close() })

	// 服务器只读取请求，不做任何响应。
	go func() {
		scanner := bufio.NewScanner(pipes.serverRead)
		for scanner.Scan() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := conn.Call(ctx, MethodPing, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	conn.mu.Lock()
	pendingCount := len(conn.pending)
	conn.mu.Unlock()
	assert.Equal(t, 0, pendingCount, "超时后 pending 条目必须清理")
}

// TestConnDiscardsOversizedFrame 验证超长帧被丢弃且连接不会卡死。
func TestConnDiscardsOversizedFrame(t *testing.T) {
	pipes := newPipePair()
	conn := NewConn(pipes.clientRead, pipes.clientWrite)
	t.Cleanup(func() { _ = conn.Close() })

	go func() {
		scanner := bufio.NewScanner(pipes.serverRead)
		if !scanner.Scan() {
			return
		}
		// 先写一条超过上限的噪声帧，再写一条合法响应。
		_, _ = io.WriteString(pipes.serverWrite, strings.Repeat("x", maxFrameBytes+4096)+"\n")
		_, _ = io.WriteString(pipes.serverWrite, `{"jsonrpc":"2.0","id":1,"result":{"pong":true}}`+"\n")
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	raw, err := conn.Call(ctx, MethodPing, nil)
	require.NoError(t, err, "超长帧不应让连接卡死")
	assert.JSONEq(t, `{"pong":true}`, string(raw))
}

// TestConnSlowServerRequestDoesNotBlockReadLoop 验证服务端慢请求不阻塞响应投递。
func TestConnSlowServerRequestDoesNotBlockReadLoop(t *testing.T) {
	pipes := newPipePair()
	conn := NewConn(pipes.clientRead, pipes.clientWrite)
	t.Cleanup(func() { _ = conn.Close() })

	release := make(chan struct{})
	defer close(release)
	conn.SetHandler("slow/method", func(_ context.Context, _ string, _ json.RawMessage) (any, error) {
		<-release
		return map[string]any{"ok": true}, nil
	})

	go func() {
		// 先发起一个慢请求，随后立刻回复客户端的 ping。
		_, _ = io.WriteString(pipes.serverWrite, `{"jsonrpc":"2.0","id":100,"method":"slow/method"}`+"\n")
		scanner := bufio.NewScanner(pipes.serverRead)
		if !scanner.Scan() {
			return
		}
		_, _ = io.WriteString(pipes.serverWrite, `{"jsonrpc":"2.0","id":1,"result":{"pong":true}}`+"\n")
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	raw, err := conn.Call(ctx, MethodPing, nil)
	elapsed := time.Since(start)
	require.NoError(t, err)
	assert.JSONEq(t, `{"pong":true}`, string(raw))
	assert.Less(t, elapsed, 2*time.Second, "服务端慢请求不应阻塞响应投递")
}

// TestConnSetNotifyHandler 验证通知处理器可注册并被正确调用。
func TestConnSetNotifyHandler(t *testing.T) {
	pipes := newPipePair()
	conn := NewConn(pipes.clientRead, pipes.clientWrite)
	t.Cleanup(func() { _ = conn.Close() })

	received := make(chan string, 4)
	conn.SetNotifyHandler(func(method string, _ json.RawMessage) {
		received <- method
	})

	_, err := io.WriteString(pipes.serverWrite, `{"jsonrpc":"2.0","method":"notifications/message","params":{}}`+"\n")
	require.NoError(t, err)

	select {
	case method := <-received:
		assert.Equal(t, "notifications/message", method)
	case <-time.After(3 * time.Second):
		t.Fatal("未收到通知回调")
	}
}

// TestConnSetNotifyHandlerConcurrent 验证并发注册通知处理器不产生数据竞争。
func TestConnSetNotifyHandlerConcurrent(t *testing.T) {
	pipes := newPipePair()
	conn := NewConn(pipes.clientRead, pipes.clientWrite)
	t.Cleanup(func() { _ = conn.Close() })

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			conn.SetNotifyHandler(func(method string, _ json.RawMessage) {})
			_, _ = io.WriteString(pipes.serverWrite, `{"jsonrpc":"2.0","method":"notifications/message","params":{}}`+"\n")
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("并发注册通知处理器超时")
	}
}

// TestListAllDetectsRepeatedCursor 验证重复游标会被识别，避免分页死循环。
func TestListAllDetectsRepeatedCursor(t *testing.T) {
	caller := newFakeCaller()
	caller.on(MethodToolsList, func(json.RawMessage) (any, error) {
		return ToolsListResult{Tools: []Tool{{Name: "a"}}, NextCursor: "same-cursor"}, nil
	})

	_, err := listAll[Tool](context.Background(), caller, MethodToolsList, "tools", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "重复游标")
}

// TestListAllRejectsInvalidNextCursor 验证非法 nextCursor 会返回错误而不是被静默吞掉。
func TestListAllRejectsInvalidNextCursor(t *testing.T) {
	caller := newFakeCaller()
	caller.on(MethodToolsList, func(json.RawMessage) (any, error) {
		return map[string]any{"tools": []Tool{{Name: "a"}}, "nextCursor": 123}, nil
	})

	_, err := listAll[Tool](context.Background(), caller, MethodToolsList, "tools", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nextCursor")
}

// TestHTTPTransportRejectsOversizedResponse 验证超大 JSON 响应被拒绝。
func TestHTTPTransportRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"data":"`)
		chunk := strings.Repeat("x", 64*1024)
		for i := 0; i < (maxHTTPResponseBytes/len(chunk))+2; i++ {
			_, _ = io.WriteString(w, chunk)
		}
		_, _ = io.WriteString(w, `"}}`)
	}))
	defer server.Close()

	transport := NewHTTPTransport(server.URL, nil, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := transport.Send(ctx, RPCRequest{JSONRPC: JSONRPCVersion, ID: json.RawMessage("1"), Method: MethodPing})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "上限")
}

// TestHTTPTransportSkipsMismatchedSSEID 验证 SSE 帧按请求 ID 关联。
func TestHTTPTransportSkipsMismatchedSSEID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"result\":{\"wrong\":true}}\n\n")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"right\":true}}\n\n")
	}))
	defer server.Close()

	transport := NewHTTPTransport(server.URL, nil, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp, err := transport.Send(ctx, RPCRequest{JSONRPC: JSONRPCVersion, ID: json.RawMessage("7"), Method: MethodPing})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.JSONEq(t, `{"right":true}`, string(resp.Result), "必须返回与请求 ID 匹配的响应帧")
}

// TestManagerConnectAllReplacesPreviousConnections 验证重建连接会关闭旧连接并清空陈旧注册表。
func TestManagerConnectAllReplacesPreviousConnections(t *testing.T) {
	manager := NewManager(BuildClientRuntimeConfig(defaultMCPConfig()), nil, false)
	old := newFakeConnection(t, "old-server", []Tool{{Name: "old-tool"}}, nil, nil)

	manager.mu.Lock()
	manager.connections["old-server"] = old
	manager.toolToServer["old-tool"] = "old-server"
	manager.mu.Unlock()

	require.NoError(t, manager.ConnectAll(context.Background(), nil))

	assert.Equal(t, 0, manager.ServerCount(), "重建后旧连接不应残留")
	assert.False(t, manager.IsMCPTool("old-tool"), "重建后不应保留指向旧连接的工具条目")
	assert.False(t, old.IsConnected(), "被替换的连接必须被关闭")
}

// TestManagerConnectOneDetectsTimeout 验证建连超时被正确识别（判断必须早于 cancel）。
func TestManagerConnectOneDetectsTimeout(t *testing.T) {
	manager := NewManager(BuildClientRuntimeConfig(defaultMCPConfig()), nil, false)
	cfg := ServerRuntimeConfig{
		Name:      "timeout-server",
		Transport: TransportStreamableHTTP,
		URL:       "http://127.0.0.1:1",
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()

	result := manager.connectOne(ctx, cfg)
	assert.True(t, result.timedOut, "过期上下文导致的建连失败应被识别为超时")
	assert.False(t, result.connected)
}

// TestStdioHandleCloseIsIdempotent 验证 stdio 句柄重复关闭不返回错误。
func TestStdioHandleCloseIsIdempotent(t *testing.T) {
	command, args := longRunningCommand()
	handle, err := StartStdioProcess(command, args, nil)
	require.NoError(t, err)
	require.Positive(t, handle.PID())

	// Conn.Close 会关闭 stdout/stdin 管道，随后 StdioHandle.Close 再次关闭同一批管道，
	// 旧实现会把 “文件已关闭” 当成真实错误返回。
	conn := NewConn(handle.Stdout, handle.Stdin)
	require.NoError(t, conn.Close())
	require.NoError(t, handle.Close(), "重复关闭管道不应返回错误")
	require.NoError(t, handle.Close(), "重复关闭 stdio 句柄应返回缓存结果")
}

// TestStartStdioProcessRejectsEmptyCommand 验证缺少 command 时不会启动进程。
func TestStartStdioProcessRejectsEmptyCommand(t *testing.T) {
	handle, err := StartStdioProcess("", nil, nil)
	require.Error(t, err)
	assert.Nil(t, handle)
}

// TestStartStdioProcessReportsMissingBinary 验证可执行文件不存在时返回启动错误。
func TestStartStdioProcessReportsMissingBinary(t *testing.T) {
	handle, err := StartStdioProcess("wzai-not-exist-binary", nil, nil)
	require.Error(t, err)
	assert.Nil(t, handle)
	assert.NotContains(t, err.Error(), "进程已启动")
}

// TestConnectionCloseWithStdioTransportIsClean 验证 stdio 连接关闭不产生虚假错误。
func TestConnectionCloseWithStdioTransportIsClean(t *testing.T) {
	command, args := longRunningCommand()
	handle, err := StartStdioProcess(command, args, nil)
	require.NoError(t, err)

	conn := NewConn(handle.Stdout, handle.Stdin)
	connection := NewConnection(
		ServerRuntimeConfig{Name: "stdio-clean", Transport: TransportStdio, Command: command, Args: args},
		BuildClientRuntimeConfig(defaultMCPConfig()), nil, false,
	)
	connection.mu.Lock()
	connection.stdio = handle
	connection.caller = conn
	connection.connected = true
	connection.mu.Unlock()

	require.NoError(t, connection.Close(), "关闭 stdio 连接不应返回“文件已关闭”错误")
}

// TestExecCommandNotStartedDoesNotLeak 验证未启动的进程不会被误判为成功。
func TestExecCommandNotStartedDoesNotLeak(t *testing.T) {
	cmd := exec.Command("wzai-not-exist-binary")
	err := cmd.Run()
	require.Error(t, err)
	assert.Nil(t, cmd.ProcessState)
}
