package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp_agent.py 取消 prompt 与 run_turn / run_batch 的回归测试：
//   - 策略/上下文提示、批次认领与前缀缺失、上下文/图片 prompt 组装；
//   - turn/idle/approval watchdog 超时、provider 取消、ACPRequestError、非 end_turn stopReason；
//   - 任务状态与队列/持久化/历史收尾、取消确认结果。

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
)

func withPromptReply(
	base func(*RPCRequest) scriptedReply,
	onPrompt func(*RPCRequest) scriptedReply,
) func(*RPCRequest) scriptedReply {
	return func(req *RPCRequest) scriptedReply {
		if req.Method == MethodSessionPrompt {
			return onPrompt(req)
		}
		return base(req)
	}
}

func promptPartsFromParams(params map[string]any) []any {
	prompt, _ := params["prompt"].([]any)
	return prompt
}

func waitForRequestCount(t *testing.T, getServers func() []*scriptedACPServer, method string, want int) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		count := countRequests(allRequests(getServers()), method)
		if count >= want || time.Now().After(deadline) {
			return count
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func scopeStopReasonOf(agent *AcpAgent, scopeKey string) string {
	agent.tracker.mu.Lock()
	defer agent.tracker.mu.Unlock()
	scope := agent.tracker.scopes[scopeKey]
	if scope == nil || scope.StopReason == nil {
		return ""
	}
	return *scope.StopReason
}

func TestAcpAgentRunBatchSuccessPromptAssemblyAndImage(t *testing.T) {
	var counter atomic.Int32
	reply := withPromptReply(standardAcpAgentReply(&counter), func(req *RPCRequest) scriptedReply {
		return scriptedReply{result: map[string]any{"stopReason": "end_turn"}}
	})
	agent, _, getServers := newAcpAgentWithTransportFactory(t, nil, reply)
	agent.SetPolicyProvider(func() string { return "POLICY-TEXT" })
	agent.SetContextProvider(func() string { return "CONTEXT-TEXT" })
	require.NoError(t, agent.Load())
	ctx := context.Background()

	// 同聊天两条入队记录组成一个批次。
	id1, err := agent.Enqueue("hello1", nil, "user", "chat-1", "")
	require.NoError(t, err)
	id2, err := agent.Enqueue("hello2", nil, "user", "chat-1", "")
	require.NoError(t, err)

	require.NoError(t, agent.RunTurn(ctx))
	servers := getServers()
	require.Len(t, servers, 1)
	params := servers[0].lastParams(t, MethodSessionPrompt)
	parts := promptPartsFromParams(params)
	require.Len(t, parts, 4)
	texts := make([]string, 0, len(parts))
	for _, raw := range parts {
		part, _ := raw.(map[string]any)
		assert.Equal(t, "text", part["type"])
		texts = append(texts, stringValueOrEmpty(part["text"]))
	}
	assert.Equal(t, []string{"POLICY-TEXT", "CONTEXT-TEXT", "hello1", "hello2"}, texts)

	// 任务状态：completed/end_turn；队列、pending、turn token 清空；落盘。
	for _, id := range []string{id1, id2} {
		task := agent.tracker.FindTask(id)
		require.NotNil(t, task)
		assert.Equal(t, TaskStatusCompleted, task.Status)
	}
	assert.Equal(t, "end_turn", scopeStopReasonOf(agent, "chat-1"))
	assert.Empty(t, agent.inboxSnapshot())
	assert.Equal(t, "", agent.CurrentTurnToken("chat-1"))
	assert.Equal(t, "end_turn", stringValueOrEmpty(agent.backendState["stop_reason"]))
	policyHash := fmt.Sprintf("%x", sha256.Sum256([]byte("POLICY-TEXT")))
	entry := agent.SessionRecord("chat-1")
	assert.Equal(t, policyHash, entry["policy"])
	_, hasUpdated := entry["updated_at"]
	assert.True(t, hasUpdated)
	stateMap, _, err := readJSONMapIfExists(agent.StatePath())
	require.NoError(t, err)
	current := stateMap["backends"].(map[string]any)["acp"].(map[string]any)
	assert.Empty(t, toMapSlice(stateMap["inbox"]))
	pendingTurns, _ := current["pending_turns"].(map[string]any)
	assert.Empty(t, pendingTurns)

	// 空队列 RunTurn 直接返回。
	require.NoError(t, agent.RunTurn(ctx))
	assert.Equal(t, 1, countRequests(allRequests(getServers()), MethodSessionPrompt))

	// 第二轮：策略未变化 ⇒ 不再附加策略文本，只附加上下文与任务。
	require.NoError(t, agent.Load())
	_, err = agent.Enqueue("third", nil, "user", "chat-1", "")
	require.NoError(t, err)
	require.NoError(t, agent.RunTurn(ctx))
	params = servers[0].lastParams(t, MethodSessionPrompt)
	parts = promptPartsFromParams(params)
	require.Len(t, parts, 2)
	first, _ := parts[0].(map[string]any)
	second, _ := parts[1].(map[string]any)
	assert.Equal(t, "CONTEXT-TEXT", first["text"])
	assert.Equal(t, "third", second["text"])

	// 带图片的任务：能力声明 image=true ⇒ prompt 含 image 块。
	pngData := []byte("\x89PNG\r\n\x1a\npayload")
	_, err = agent.Enqueue("with-image", []*message.ImageComponent{{
		ByteComponent: message.ByteComponent{BinaryData: pngData},
	}}, "user", "chat-1", "")
	require.NoError(t, err)
	require.NoError(t, agent.RunTurn(ctx))
	params = servers[0].lastParams(t, MethodSessionPrompt)
	parts = promptPartsFromParams(params)
	require.Len(t, parts, 3)
	imgPart, _ := parts[2].(map[string]any)
	assert.Equal(t, "image", imgPart["type"])
	assert.Equal(t, "image/png", imgPart["mimeType"])
	assert.Equal(t, base64.StdEncoding.EncodeToString(pngData), imgPart["data"])

	// 通道未知/空值不 panic：直接调用 RunBatch 空批次返回 nil。
	require.NoError(t, agent.RunBatch(ctx, "chat-1", nil))

	// 图片输入能力未声明 ⇒ 报错且任务保留在队列中。
	noImageReply := func(req *RPCRequest) scriptedReply {
		if req.Method == MethodInitialize {
			return scriptedReply{result: map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"mcpCapabilities":     map[string]any{"http": true},
					"sessionCapabilities": map[string]any{"resume": map[string]any{}, "close": map[string]any{}},
				},
			}}
		}
		return standardAcpAgentReply(new(atomic.Int32))(req)
	}
	noImgAgent, _, _ := newAcpAgentWithTransportFactory(t, nil, withPromptReply(noImageReply, func(req *RPCRequest) scriptedReply {
		return scriptedReply{result: map[string]any{"stopReason": "end_turn"}}
	}))
	noImgID, err := noImgAgent.Enqueue("img", []*message.ImageComponent{{
		ByteComponent: message.ByteComponent{BinaryData: pngData},
	}}, "user", "chat-1", "")
	require.NoError(t, err)
	err = noImgAgent.RunTurn(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未声明图片输入能力，任务保留在队列中")
	assert.Len(t, noImgAgent.inboxSnapshot(), 1, "构建 prompt 失败前不得认领任务")
	task := noImgAgent.tracker.FindTask(noImgID)
	require.NotNil(t, task)
	assert.Equal(t, TaskStatusQueued, task.Status)
}

func TestAcpAgentRunBatchTimeoutErrorsAndCancellation(t *testing.T) {
	// ---- ① turn 超时 ⇒ session/cancel 确认后 timed_out ----
	var promptDelay atomic.Int64
	slowReply := func(req *RPCRequest) scriptedReply {
		delay := time.Duration(promptDelay.Load())
		if delay > 0 {
			time.Sleep(delay)
		}
		return scriptedReply{result: map[string]any{"stopReason": "cancelled"}}
	}
	var c1 atomic.Int32
	timeoutAgent, _, getTimeoutServers := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.ACPTurnTimeout = 0.08
	}, withPromptReply(standardAcpAgentReply(&c1), slowReply))
	promptDelay.Store(int64(250 * time.Millisecond))
	require.NoError(t, timeoutAgent.Load())
	idTimeout, err := timeoutAgent.Enqueue("slow", nil, "user", "chat-1", "")
	require.NoError(t, err)
	err = timeoutAgent.RunTurn(context.Background())
	require.Error(t, err)
	var turnErr *AgentTurnError
	require.True(t, errors.As(err, &turnErr), "err=%v", err)
	assert.Contains(t, err.Error(), "单轮执行超过")
	assert.Contains(t, err.Error(), "session/cancel")
	task := timeoutAgent.tracker.FindTask(idTimeout)
	require.NotNil(t, task)
	assert.Equal(t, TaskStatusTimedOut, task.Status)
	assert.Equal(t, "timeout", scopeStopReasonOf(timeoutAgent, "chat-1"))
	assert.Contains(t, task.Error, "超时")
	assert.Equal(t, "timeout", stringValueOrEmpty(timeoutAgent.backendState["stop_reason"]))
	assert.Empty(t, timeoutAgent.inboxSnapshot())
	assert.Equal(t, "", timeoutAgent.PendingTurnChatID("chat-1"))
	assert.Equal(t, 1, waitForRequestCount(t, getTimeoutServers, MethodSessionCancel, 1),
		"超时应发送 session/cancel 通知")
	assert.Empty(t, timeoutAgent.SessionByScope("chat-1").CancelTask)

	// ---- ② approval 超时（等待权限审批期间不计 idle，但累计审批等待超时）----
	var c2 atomic.Int32
	approvalAgent, _, _ := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.ACPTurnTimeout = 0
		c.ACPIdleTimeout = 0
		c.ACPApprovalTimeout = 0.06
	}, withPromptReply(standardAcpAgentReply(&c2), slowReply))
	promptDelay.Store(int64(200 * time.Millisecond))
	require.NoError(t, approvalAgent.Load())
	idApproval, err := approvalAgent.Enqueue("need-approval", nil, "user", "chat-1", "")
	require.NoError(t, err)
	approvalAgent.tracker.AddPendingPermission(PendingPermissionOptions{
		RequestID: "req-1", ScopeKey: "chat-1", ChatID: "chat-1", SessionID: "sid-1",
		Title: "run command", Options: []map[string]any{{"optionId": "allow", "kind": "allow_once"}},
	})
	err = approvalAgent.RunTurn(context.Background())
	require.Error(t, err)
	require.True(t, errors.As(err, &turnErr))
	assert.Contains(t, err.Error(), "等待 WebUI 权限审批超过")
	assert.Contains(t, err.Error(), "释放队列槽位")
	task = approvalAgent.tracker.FindTask(idApproval)
	require.NotNil(t, task)
	assert.Equal(t, TaskStatusTimedOut, task.Status)
	assert.Contains(t, task.Error, "权限审批")
	assert.False(t, approvalAgent.tracker.HasPendingPermissions("chat-1"), "取消收尾应清理待审批记录")

	// ---- ③ ACPRequestError ⇒ failed/error + AgentTurnError ----
	errorReply := func(req *RPCRequest) scriptedReply {
		return scriptedReply{errCode: CodeInternalError, errMessage: "backend boom"}
	}
	var c3 atomic.Int32
	errAgent, _, _ := newAcpAgentWithTransportFactory(t, nil,
		withPromptReply(standardAcpAgentReply(&c3), errorReply))
	require.NoError(t, errAgent.Load())
	idErr, err := errAgent.Enqueue("boom", nil, "user", "chat-1", "")
	require.NoError(t, err)
	err = errAgent.RunTurn(context.Background())
	require.Error(t, err)
	require.True(t, errors.As(err, &turnErr))
	assert.Contains(t, err.Error(), "backend boom")
	task = errAgent.tracker.FindTask(idErr)
	require.NotNil(t, task)
	assert.Equal(t, TaskStatusFailed, task.Status)
	assert.Equal(t, "error", scopeStopReasonOf(errAgent, "chat-1"))
	assert.Equal(t, "error", stringValueOrEmpty(errAgent.backendState["stop_reason"]))
	assert.Empty(t, errAgent.inboxSnapshot())

	// ---- ④ 非 end_turn stopReason ⇒ failed/<stopReason> + AgentTurnError ----
	var c4 atomic.Int32
	stopAgent, _, _ := newAcpAgentWithTransportFactory(t, nil,
		withPromptReply(standardAcpAgentReply(&c4), func(req *RPCRequest) scriptedReply {
			return scriptedReply{result: map[string]any{"stopReason": "max_tokens"}}
		}))
	require.NoError(t, stopAgent.Load())
	idStop, err := stopAgent.Enqueue("truncate", nil, "user", "chat-1", "")
	require.NoError(t, err)
	err = stopAgent.RunTurn(context.Background())
	require.Error(t, err)
	require.True(t, errors.As(err, &turnErr))
	assert.Contains(t, err.Error(), "未正常完成：max_tokens")
	task = stopAgent.tracker.FindTask(idStop)
	require.NotNil(t, task)
	assert.Equal(t, TaskStatusFailed, task.Status)
	assert.Equal(t, "max_tokens", scopeStopReasonOf(stopAgent, "chat-1"))
	assert.Equal(t, "max_tokens", stringValueOrEmpty(stopAgent.backendState["stop_reason"]))
	_, hasUpdated := stopAgent.SessionRecord("chat-1")["updated_at"]
	assert.True(t, hasUpdated)
	// 收尾后队列已清空。
	assert.Empty(t, stopAgent.inboxSnapshot())

	// ---- ⑤ 调用方 ctx 取消 ⇒ cancelled + 摘除/取消确认 ----
	var c5 atomic.Int32
	cancelAgent, _, getCancelServers := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.ACPTurnTimeout = 0
	}, withPromptReply(standardAcpAgentReply(&c5), slowReply))
	promptDelay.Store(int64(250 * time.Millisecond))
	require.NoError(t, cancelAgent.Load())
	idCancel, err := cancelAgent.Enqueue("cancel me", nil, "user", "chat-1", "")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if countRequests(allRequests(getCancelServers()), MethodSessionPrompt) > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	err = cancelAgent.RunTurn(ctx)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled), "err=%v", err)
	task = cancelAgent.tracker.FindTask(idCancel)
	require.NotNil(t, task)
	assert.Equal(t, TaskStatusCancelled, task.Status)
	assert.Equal(t, "cancelled", scopeStopReasonOf(cancelAgent, "chat-1"))
	assert.Equal(t, "任务已取消", task.Error)
	assert.Equal(t, "cancelled", stringValueOrEmpty(cancelAgent.backendState["stop_reason"]))
	assert.Empty(t, cancelAgent.inboxSnapshot())
	assert.Equal(t, 1, waitForRequestCount(t, getCancelServers, MethodSessionCancel, 1))
	assert.Equal(t, "", cancelAgent.CurrentTurnToken("chat-1"))
}

func TestAcpAgentCancelPromptSharedOutcome(t *testing.T) {
	// 直接测试 CancelPrompt 的共享取消结果与 connection=nil 分支。
	agent, _ := newTestAcpAgent(t, nil)
	agent.BindOpenSession("chat-1", "sid-1")
	agent.RegisterScopeTurn("chat-1", "tok-cancel")
	// 没有连接 ⇒ 直接摘除会话并记录 detached。
	agent.mu.Lock()
	agent.connection = nil
	agent.mu.Unlock()
	ch := make(chan PromptTaskResult, 1)
	ack := agent.CancelPrompt("chat-1", "sid-1", "tok-cancel", ch)
	assert.False(t, ack)
	ackRead, detached := agent.ReadTurnCancelOutcome("tok-cancel")
	assert.False(t, ackRead)
	assert.True(t, detached)
	assert.True(t, agent.IsSessionAbandoned("sid-1"))
	// 空 token 不共享、直接走一次清理。
	ack = agent.CancelPrompt("chat-1", "sid-1", "", ch)
	assert.False(t, ack)
}
