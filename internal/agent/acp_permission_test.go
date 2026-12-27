package agent

// ACP 权限请求的**人工授权**回归测试。
//
// 背景：ACP 客户端是**外部程序**（我们启动它，但它可以请求任何工具）。
// 早期实现在 handleServerRequest 里看到 `allow_once` 选项就**自动选中** ⇒
// 外部 Agent 要权限就自动给 ⇒ 第三方进程拿到我们核心工具的无条件授权 ✗。
//
// 现在改为走**已有的审批通道**（internal/authz 的审批门 ⇒ WebUI 审批页 /
// `human approve`）：操作员在已经在用的地方批 ✓，不另造一套 ✓。
//
// 关键性质：
//   - 无人应答 ⇒ **失败关闭**（不批准）✓；
//   - 批准只对**本次请求**有效 ⇒ 下一次同样的请求**仍需重新批准** ✓。
//
// ⚠️ 本文件**自带**内存管道与审批门桩，不复用 acp_test.go 里的
// newConnectedPair：那样两个测试文件会互相依赖。

import (
	"bufio"
	"encoding/json"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/authz"
)

// permissionOutcome 是客户端收到的权限响应结果（ACP 的 outcome 结构）。
type permissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId"`
}

// permissionClient 是内存 ACP 服务端，专门用来发权限请求并读客户端的响应。
type permissionClient struct {
	writer *FrameWriter
	reader *bufio.Reader

	mu       sync.Mutex
	outcomes []permissionOutcome
}

// newPermissionClientPair 建立一个客户端连接和一个服务端。
//
// 返回 (客户端 Connection, 服务端 permissionClient)。
// 服务端把 session/request_permission 写给客户端，并读取客户端的响应。
func newPermissionClientPair(t *testing.T, opts ConnectionOptions) (*Connection, *permissionClient) {
	t.Helper()

	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()

	server := &permissionClient{
		writer: NewFrameWriter(serverWrite),
		reader: bufio.NewReader(serverRead),
	}

	opts.Timeout = 2 * time.Second
	conn := NewConnection(NewPipeTransport(struct {
		io.Reader
		io.Writer
		io.Closer
	}{Reader: clientRead, Writer: clientWrite, Closer: CloserFunc(func() error {
		_ = clientRead.Close()
		_ = clientWrite.Close()
		return nil
	})}), opts)

	t.Cleanup(func() { _ = conn.Close() })
	return conn, server
}

// requestPermission 模拟外部 Agent 发起一次权限请求。
func (p *permissionClient) requestPermission(t *testing.T, id int64, toolCallID string) {
	t.Helper()
	req, err := NewRPCRequest(id, MethodRequestPermission, map[string]any{
		"sessionId":  "sess-1",
		"toolCallId": toolCallID,
		"title":      "执行 run_command",
		"options": []map[string]any{
			{"optionId": "opt-allow-once", "kind": "allow_once"},
			{"optionId": "opt-allow-always", "kind": "allow_always"},
			{"optionId": "opt-reject", "kind": "reject_once"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, p.writer.WriteMessage(req))
}

// awaitOutcome 读取客户端对权限请求的响应。
func (p *permissionClient) awaitOutcome(t *testing.T, timeout time.Duration) permissionOutcome {
	t.Helper()
	type result struct {
		out permissionOutcome
		err error
	}
	ch := make(chan result, 1)
	go func() {
		reader := NewFrameReader(p.reader)
		for {
			data, err := reader.ReadMessage()
			if err != nil {
				ch <- result{err: err}
				return
			}
			req, resp, err := ParseRPCMessage(data)
			if err != nil || resp == nil || req != nil {
				continue
			}
			var payload struct {
				Outcome permissionOutcome `json:"outcome"`
			}
			if err := json.Unmarshal(resp.Result, &payload); err != nil {
				continue
			}
			ch <- result{out: payload.Outcome}
			return
		}
	}()
	select {
	case r := <-ch:
		require.NoError(t, r.err)
		return r.out
	case <-time.After(timeout):
		t.Fatal("等待客户端权限响应超时")
		return permissionOutcome{}
	}
}

// newPermissionTestGate 建一个审批门（状态文件落在临时目录，不污染源码树）。
func newPermissionTestGate(t *testing.T) *authz.Gate {
	t.Helper()
	return authz.NewGateAtPath(authz.ApprovalOptions{
		Mode:            authz.ModeAsk,
		AutoApproveSafe: true,
		AskWait:         5 * time.Second,
	}, nil, filepath.Join(t.TempDir(), "approval_state.json"))
}

// resolvePending 批准（或拒绝）审批门里最早的一条待审批请求。
func resolvePending(t *testing.T, g *authz.Gate, approved bool) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		pending := g.ListPending()
		if len(pending) > 0 {
			require.True(t, g.Resolve(pending[0].ID, approved, false))
			return pending[0].ID
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("审批门里没有出现待审批请求")
	return ""
}

// TestACPPermissionRequestIsNotAutoApproved 验证外部客户端请求权限时
// **不会自动批准**，且无人应答时**明确失败**。
//
// 回归点：旧实现看到 allow_once 选项就自动选中 ⇒ 外部进程拿到无条件授权。
func TestACPPermissionRequestIsNotAutoApproved(t *testing.T) {
	// 场景 A：接了审批通道，但**没人应答** ⇒ 必须失败关闭。
	gate := newPermissionTestGate(t)
	conn, server := newPermissionClientPair(t, ConnectionOptions{
		Approver:     gate,
		ApprovalWait: 300 * time.Millisecond,
		SessionID:    "acp-test",
	})

	server.requestPermission(t, 9001, "call-1")

	outcome := server.awaitOutcome(t, 5*time.Second)
	require.Equal(t, "cancelled", outcome.Outcome,
		"无人应答时权限请求必须失败关闭（cancelled），实际=%+v", outcome)
	require.NotEqual(t, "opt-allow-once", outcome.OptionID,
		"不得自动选中 allow_once 选项")

	// 场景 B：根本没接审批通道 ⇒ 同样失败关闭。
	connNoGate, serverNoGate := newPermissionClientPair(t, ConnectionOptions{
		SessionID: "acp-test",
	})
	serverNoGate.requestPermission(t, 9002, "call-2")

	outcomeNoGate := serverNoGate.awaitOutcome(t, 5*time.Second)
	require.Equal(t, "cancelled", outcomeNoGate.Outcome,
		"没有审批通道时权限请求必须失败关闭，实际=%+v", outcomeNoGate)
	require.NotEqual(t, "opt-allow-once", outcomeNoGate.OptionID,
		"不得自动选中 allow_once 选项")

	_ = conn
	_ = connNoGate
}

// TestACPPermissionRequestCanBeApprovedByOperator 验证操作员在审批通道里
// 批准后该次请求**被允许**，且**下一次**同样的请求**仍需重新批准**
// （不落成永久授权）。
func TestACPPermissionRequestCanBeApprovedByOperator(t *testing.T) {
	gate := newPermissionTestGate(t)
	_, server := newPermissionClientPair(t, ConnectionOptions{
		Approver:     gate,
		ApprovalWait: 5 * time.Second,
		SessionID:    "acp-test",
	})

	// 第一次请求：操作员批准。
	server.requestPermission(t, 9101, "call-1")

	// 审批请求应当出现在**已有的审批通道**里（操作员在 WebUI 审批页能看见）。
	firstID := resolvePending(t, gate, true)

	outcome := server.awaitOutcome(t, 5*time.Second)
	require.Equal(t, "selected", outcome.Outcome, "操作员批准后应当放行，实际=%+v", outcome)
	require.Equal(t, "opt-allow-once", outcome.OptionID,
		"应当只授权本次（allow_once），不得选 allow_always")

	// 第二次请求：**同样内容** ⇒ 必须**重新**出现在待审批列表里。
	server.requestPermission(t, 9102, "call-1")

	secondID := resolvePending(t, gate, true)
	require.NotEqual(t, firstID, secondID,
		"第二次权限请求必须是独立的一条待审批项，不能继承上一次的批准")

	outcome2 := server.awaitOutcome(t, 5*time.Second)
	require.Equal(t, "selected", outcome2.Outcome, "第二次批准后应当放行，实际=%+v", outcome2)

	// 关键：**批准没有落成永久授权** ⇒ 永久允许列表必须为空。
	require.Empty(t, gate.ListPermanent(),
		"权限请求的批准不得写入永久允许列表（必须每次重新批准）")
}
