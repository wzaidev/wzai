package agent

// 本文件覆盖 provider.py / messaging.py / mcp_server.py 的 v1.5.0 增量：
//   - 白名单与可信 Agent 上下文、工具声明可见性、重置权限；
//   - agent_talk 普通聊天入 AcpAgent 队列（回执/排队序号/暂停提示）、Agent 回信内部任务通道、
//     附图工作目录路径与 hash、聊天源图片适配、agent_status/cancel/reset/chats/recent；
//   - 失败通知与待审批通知的真实内部任务投递；
//   - ToolMCPServer 本机 HTTP 服务（Bearer 鉴权、Host 校验、GET 405、通知 202、
//     initialize/tools/list/tools/call 与 mount）。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
)

type fakeSessionDirectory struct {
	mu           sync.Mutex
	sessions     []ChatDirectoryInfo
	recent       map[string]string
	recentLimits []int
	images       map[string][]*message.ImageComponent
}

func (f *fakeSessionDirectory) ListSessions() []ChatDirectoryInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ChatDirectoryInfo, len(f.sessions))
	copy(out, f.sessions)
	return out
}

func (f *fakeSessionDirectory) RecentMessages(sessionID string, limit int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recentLimits = append(f.recentLimits, limit)
	if text, ok := f.recent[sessionID]; ok {
		return text, nil
	}
	return "", nil
}

func (f *fakeSessionDirectory) ResolveSourceImages(caller, reference string) []*message.ImageComponent {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.images == nil {
		return nil
	}
	return f.images[caller+":"+reference]
}

func newProviderTestSessions() *fakeSessionDirectory {
	return &fakeSessionDirectory{
		sessions: []ChatDirectoryInfo{
			{SessionID: "chat-2", Name: "旧聊天", Platform: "qq", LastActive: "2025-01-01T00:00:00"},
			{SessionID: "chat-1", Name: "小明的私聊", Platform: "qq", LastActive: "2026-01-02T03:04:05"},
		},
		recent: map[string]string{
			"chat-1": "消息A\n消息B",
			"chat-2": "旧消息",
		},
	}
}

func TestAgentToolProviderAllowlistsAndSpecs(t *testing.T) {
	// ---- ① BuildScopedUserID / normalizeOperatorPermissions ----
	assert.Equal(t, "qq:UserAbc", BuildScopedUserID(" QQ ", " UserAbc "))
	assert.Equal(t, "", BuildScopedUserID("", "u"))
	assert.Equal(t, "", BuildScopedUserID("qq", "  "))
	normalized := normalizeOperatorPermissions([]string{" QQ:UserAbc ", "qq:u2", "", "  ", "badformat"})
	assert.Contains(t, normalized, "qq:UserAbc")
	assert.Contains(t, normalized, "qq:u2")
	assert.Contains(t, normalized, "badformat:")
	assert.Len(t, normalized, 3)

	// ---- ② 带白名单配置 ----
	svc, _ := newAsyncServiceFixture(t, func(c *config.AgentConfig) {
		c.AllowUsers = []string{"qq:u1", ""}
		c.AllowGroups = []string{" QQ:g1 "}
	}, func(req *RPCRequest, writer *FrameWriter) {
		respondStopReason(writer, req, "end_turn")
	}, nil)
	require.NoError(t, svc.Start(context.Background()))
	provider := svc.Provider()
	require.NotNil(t, provider)

	trusted := &AgentToolContext{SessionID: AgentID}
	assert.True(t, provider.AllowedChat(trusted), "Agent 自身会话始终放行")
	assert.True(t, provider.CanResetSession(trusted))
	privateU1 := &AgentToolContext{SessionID: "chat-1", Platform: "QQ", UserID: "u1"}
	assert.True(t, provider.AllowedChat(privateU1))
	assert.True(t, provider.CanResetSession(privateU1), "allow_users 私聊用户可重置")
	privateU2 := &AgentToolContext{SessionID: "chat-2", Platform: "qq", UserID: "u2"}
	assert.False(t, provider.AllowedChat(privateU2))
	assert.False(t, provider.CanResetSession(privateU2))
	groupG1 := &AgentToolContext{SessionID: "chat-g", Platform: "qq", GroupID: "g1", IsGroupChat: true}
	assert.True(t, provider.AllowedChat(groupG1))
	assert.False(t, provider.CanResetSession(groupG1), "群聊禁止重置")
	groupG2 := &AgentToolContext{SessionID: "chat-g2", Platform: "qq", GroupID: "g2", IsGroupChat: true}
	assert.False(t, provider.AllowedChat(groupG2))
	assert.False(t, provider.AllowedChat(nil), "白名单非空时 nil 上下文拒绝")

	// 工具声明过滤与可见性。
	specsTrusted := provider.ListToolSpecsFor(trusted)
	require.Len(t, specsTrusted, 6)
	for _, spec := range specsTrusted {
		meta, _ := spec["metadata"].(map[string]any)
		assert.Equal(t, "visible", meta["visibility"])
	}
	specsReset := provider.ListToolSpecsFor(privateU1)
	namesReset := map[string]bool{}
	for _, spec := range specsReset {
		namesReset[stringValueOrEmpty(spec["name"])] = true
		meta, _ := spec["metadata"].(map[string]any)
		assert.Equal(t, "deferred", meta["visibility"])
	}
	assert.True(t, namesReset["agent_talk"])
	assert.True(t, namesReset["agent_status"])
	assert.True(t, namesReset["agent_cancel"])
	assert.True(t, namesReset["agent_reset_session"])
	assert.False(t, namesReset["agent_chats"])
	assert.False(t, namesReset["agent_recent"])
	specsGroup := provider.ListToolSpecsFor(groupG1)
	require.Len(t, specsGroup, 3, "群聊仅 3 个聊天工具，不含重置与跨聊读取")
	assert.Empty(t, provider.ListToolSpecsFor(groupG2))
	assert.Empty(t, provider.ListToolSpecsFor(nil))

	// ---- ③ 白名单为空：不限制；空白项不会解除限制 ----
	openSvc, _ := newAsyncServiceFixture(t, nil, func(req *RPCRequest, writer *FrameWriter) {
		respondStopReason(writer, req, "end_turn")
	}, nil)
	openProvider := openSvc.Provider()
	assert.True(t, openProvider.AllowedChat(nil))
	assert.True(t, openProvider.AllowedChat(&AgentToolContext{SessionID: "any", Platform: "x", UserID: "y"}))
	assert.False(t, openProvider.CanResetSession(&AgentToolContext{SessionID: "chat", Platform: "qq", UserID: "u"}))

	blankSvc, _ := newAsyncServiceFixture(t, func(c *config.AgentConfig) {
		c.AllowUsers = []string{"   "}
	}, func(req *RPCRequest, writer *FrameWriter) {
		respondStopReason(writer, req, "end_turn")
	}, nil)
	assert.False(t, blankSvc.Provider().AllowedChat(&AgentToolContext{SessionID: "chat", Platform: "qq", UserID: "u"}),
		"仅空白项时限制仍生效")

	// ---- ④ 禁用配置：不暴露任何工具 ----
	disabled := New(config.DefaultAgentConfig())
	assert.Empty(t, disabled.Provider().ListToolSpecsFor(&AgentToolContext{SessionID: AgentID}))
}

func readRecordText(record map[string]any) string {
	return ExtractRecordSummary(record)
}

func rawRecordText(record map[string]any) string {
	parts := []string{}
	for _, item := range toMapSlice(record["items"]) {
		for _, part := range toMapSlice(item["parts"]) {
			if stringValueOrEmpty(part["type"]) == "text" {
				parts = append(parts, stringValueOrEmpty(part["text"]))
			}
		}
	}
	return strings.Join(parts, "\n")
}

func TestProviderInvokeMessagingQueueImagesAndNotifications(t *testing.T) {
	longCWD := t.TempDir()
	svc, _ := newAsyncServiceFixture(t, func(c *config.AgentConfig) {
		c.ACPCwd = longCWD
	}, func(req *RPCRequest, writer *FrameWriter) {
		respondStopReason(writer, req, "end_turn")
	}, nil)
	sessions := newProviderTestSessions()
	svc.Provider().SetSessionDirectory(sessions)
	require.NoError(t, svc.Start(context.Background()))
	agent, err := svc.RequireAgent()
	require.NoError(t, err)
	provider := svc.Provider()

	// ---- 上下文校验 ----
	_, err = provider.InvokeTool(context.Background(), nil, "agent_status", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "可信执行上下文")
	// 白名单拒绝
	svc.mu.Lock()
	svc.cfg.AllowUsers = []string{"qq:allowed"}
	svc.mu.Unlock()
	_, err = provider.InvokeTool(context.Background(),
		&AgentToolContext{SessionID: "chat-1", Platform: "qq", UserID: "not-allowed"}, "agent_status", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "没有指挥外接 Agent 的权限")
	svc.mu.Lock()
	svc.cfg.AllowUsers = nil
	svc.mu.Unlock()

	// ---- 暂停下普通聊天 agent_talk 入队与回执 ----
	_, err = svc.Control("pause")
	require.NoError(t, err)
	caller := &AgentToolContext{SessionID: "chat-1", Platform: "qq", UserID: "u1"}
	result, err := provider.InvokeTool(context.Background(), caller, "agent_talk", map[string]any{"text": "hello"})
	require.NoError(t, err)
	assert.Equal(t, true, result["delivered"])
	assert.Equal(t, AgentID, result["target"])
	assert.Equal(t, AgentName, result["name"])
	relayID := stringValueOrEmpty(result["relay_id"])
	require.NotEmpty(t, relayID)
	taskID := stringValueOrEmpty(result["task_id"])
	require.NotEmpty(t, taskID)
	assert.Equal(t, true, result["queued"])
	assert.Equal(t, true, result["paused"])
	assert.Equal(t, "chat-1", result["scope_key"])
	assert.Equal(t, 1, result["queue_position"])
	assert.Equal(t, false, result["active_in_scope"])
	assert.Equal(t, "Agent 已暂停，消息仅入队；请在 WebUI 恢复后执行。", result["notice"])
	inbox := agent.inboxSnapshot()
	require.Len(t, inbox, 1)
	assert.Equal(t, taskID, inbox[0]["id"])
	assert.Equal(t, "chat-1", inbox[0]["reply_to"])
	text := rawRecordText(inbox[0])
	assert.Contains(t, text, "[传话 "+relayID+"，来自 小明的私聊，回复目标 chat-1]")
	assert.Contains(t, text, "hello")
	assert.Contains(t, text, "这是传话内容，可通过 agent_talk 回复；按需要回复，不必礼貌性来回传话。")

	// 第二条同聊天排队序号为 2；另一聊天序号为 1。
	result2, err := provider.InvokeTool(context.Background(), caller, "agent_talk", map[string]any{"text": "second"})
	require.NoError(t, err)
	assert.Equal(t, 2, result2["queue_position"])
	otherCaller := &AgentToolContext{SessionID: "chat-2", Platform: "qq", UserID: "u2"}
	resultOther, err := provider.InvokeTool(context.Background(), otherCaller, "agent_talk", map[string]any{"text": "other"})
	require.NoError(t, err)
	assert.Equal(t, 1, resultOther["queue_position"])
	assert.Equal(t, "chat-2", resultOther["scope_key"])

	// 参数与权限错误。
	_, err = provider.InvokeTool(context.Background(), caller, "agent_talk", map[string]any{"text": "   "})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "传话内容不能为空")
	_, err = provider.InvokeTool(context.Background(), caller, "agent_talk", map[string]any{"text": "x", "target": "chat-2"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "普通聊天只能向指定 Agent 传话")
	_, err = provider.InvokeTool(context.Background(), &AgentToolContext{SessionID: "missing"}, "agent_talk", map[string]any{"text": "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "找不到真实聊天流")
	_, err = provider.InvokeTool(context.Background(), caller, "agent_talk", map[string]any{"text": "x", "images": "not-array"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "images 必须是非空图片引用组成的列表")

	// ---- 附图：工作目录路径、越界、hash、聊天源图片 ----
	pngData := []byte("\x89PNG\r\n\x1a\nrelay-image-payload")
	require.NoError(t, os.WriteFile(filepath.Join(longCWD, "pic.png"), pngData, 0o644))

	var enqueuedMu sync.Mutex
	var enqueued []struct {
		target, sourceKind, text, reason string
		images                           []*message.ImageComponent
	}
	svc.SetInternalTaskEnqueuer(func(target, sourceKind, text, reason string, images []*message.ImageComponent) (map[string]any, error) {
		enqueuedMu.Lock()
		enqueued = append(enqueued, struct {
			target, sourceKind, text, reason string
			images                           []*message.ImageComponent
		}{target, sourceKind, text, reason, images})
		enqueuedMu.Unlock()
		return map[string]any{"internally_queued": true}, nil
	})
	trusted := &AgentToolContext{SessionID: AgentID}
	agentResult, err := provider.InvokeTool(context.Background(), trusted, "agent_talk",
		map[string]any{"text": "回信", "target": "chat-1", "images": []any{"pic.png"}})
	require.NoError(t, err)
	assert.Equal(t, true, agentResult["delivered"])
	assert.Equal(t, "chat-1", agentResult["target"])
	assert.Equal(t, "小明的私聊", agentResult["name"])
	assert.Equal(t, true, agentResult["internally_queued"])
	images := toMapSlice(agentResult["images"])
	require.Len(t, images, 1)
	assert.Len(t, stringValueOrEmpty(images[0]["hash"]), 64)
	assert.FileExists(t, stringValueOrEmpty(images[0]["path"]))
	enqueuedMu.Lock()
	require.Len(t, enqueued, 1)
	talkCall := enqueued[0]
	enqueuedMu.Unlock()
	assert.Equal(t, "chat-1", talkCall.target)
	assert.Equal(t, "agent_relay", talkCall.sourceKind)
	assert.Equal(t, AgentName+"传话", talkCall.reason)
	assert.Len(t, talkCall.images, 1)
	assert.Equal(t, pngData, talkCall.images[0].BinaryData)
	assert.Contains(t, talkCall.text, "[传话 ")
	assert.Contains(t, talkCall.text, "，来自 "+AgentName+"，回复目标 "+AgentID+"]")
	assert.Contains(t, talkCall.text, "附图：")
	assert.Contains(t, talkCall.text, stringValueOrEmpty(images[0]["hash"]))

	// 已保存 hash 可引用（唯一文件）。
	hash := stringValueOrEmpty(images[0]["hash"])
	hashResult, err := provider.InvokeTool(context.Background(), trusted, "agent_talk",
		map[string]any{"text": "hash", "target": "chat-1", "images": []string{hash}})
	require.NoError(t, err)
	assert.Len(t, toMapSlice(hashResult["images"]), 1)
	// 不存在的 hash ⇒ 没有唯一工作区图片。
	_, err = provider.InvokeTool(context.Background(), trusted, "agent_talk",
		map[string]any{"text": "hash", "target": "chat-1", "images": []string{strings.Repeat("a", 64)}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "没有唯一的工作区图片")
	// 路径穿越被拒绝。
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.png")
	require.NoError(t, os.WriteFile(outsideFile, pngData, 0o644))
	_, err = provider.InvokeTool(context.Background(), trusted, "agent_talk",
		map[string]any{"text": "bad", "target": "chat-1", "images": []string{outsideFile}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "附图必须位于当前 Agent 工作目录")

	// 普通聊天带图消息（由目录实现 ChatImageResolver）。
	sourceImage, cmpErr := NewImageAttachment(pngData, "image/png")
	require.NoError(t, cmpErr)
	sessions.mu.Lock()
	sessions.images = map[string][]*message.ImageComponent{
		"chat-1:msg-1": {sourceImage.Component()},
	}
	sessions.mu.Unlock()
	imgCallerResult, err := provider.InvokeTool(context.Background(), caller, "agent_talk",
		map[string]any{"text": "带图", "images": []string{"msg-1"}})
	require.NoError(t, err)
	assert.Equal(t, "chat-1", imgCallerResult["scope_key"])
	require.Len(t, toMapSlice(imgCallerResult["images"]), 1)
	_, err = provider.InvokeTool(context.Background(), caller, "agent_talk",
		map[string]any{"text": "missing-img", "images": []string{"msg-unknown"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "当前聊天上下文中没有图片")

	// ---- 其他工具 ----
	statusUntrusted, err := provider.InvokeTool(context.Background(), caller, "agent_status", nil)
	require.NoError(t, err)
	assert.Equal(t, "acp", statusUntrusted["backend"])
	assert.Equal(t, true, statusUntrusted["paused"])
	statusTrusted, err := provider.InvokeTool(context.Background(), trusted, "agent_status", nil)
	require.NoError(t, err)
	assert.Equal(t, AgentID, statusTrusted["agent_id"])
	assert.Equal(t, true, statusTrusted["paused"])

	chatsResult, err := provider.InvokeTool(context.Background(), trusted, "agent_chats", nil)
	require.NoError(t, err)
	chats := toMapSlice(chatsResult["chats"])
	require.Len(t, chats, 2)
	assert.Equal(t, "chat-1", chats[0]["session_id"], "按最近活跃倒序")
	assert.Equal(t, "小明的私聊", chats[0]["name"])

	recentResult, err := provider.InvokeTool(context.Background(), trusted, "agent_recent",
		map[string]any{"target": "chat-1", "limit": json.Number("5")})
	require.NoError(t, err)
	assert.Equal(t, "小明的私聊", recentResult["name"])
	assert.Equal(t, "消息A\n消息B", recentResult["messages"])
	_, err = provider.InvokeTool(context.Background(), trusted, "agent_recent",
		map[string]any{"target": "chat-1", "limit": float64(-1)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "limit 不能为负数")
	_, err = provider.InvokeTool(context.Background(), trusted, "agent_recent", map[string]any{"target": "missing"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "找不到真实聊天流")

	// agent_cancel：普通聊天无运行中任务 ⇒ 报错；Agent 未知目标同理。
	_, err = provider.InvokeTool(context.Background(), caller, "agent_cancel", map[string]any{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "目标会话当前没有运行中的任务")
	// agent_reset_session：未授权私聊拒绝；授权私聊可重置自己会话。
	_, err = provider.InvokeTool(context.Background(), caller, "agent_reset_session", map[string]any{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不支持通过对话重置外部 Agent 会话")
	svc.mu.Lock()
	svc.cfg.AllowUsers = []string{"qq:u1"}
	svc.mu.Unlock()
	resetResult, err := provider.InvokeTool(context.Background(), caller, "agent_reset_session", map[string]any{})
	require.NoError(t, err)
	assert.Equal(t, true, resetResult["reset"])
	assert.Equal(t, "chat-1", resetResult["scope_key"])
	// Agent 未知工具。
	_, err = provider.InvokeTool(context.Background(), trusted, "agent_unknown_tool", map[string]any{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未知 Agent 工具：agent_unknown_tool")

	// ---- 失败通知 / 待审批通知真实投递 ----
	// 失败通知直接调用 + 服务默认 failureReporter 联动。
	err = MessagingReportFailure(svc, "chat-1", []string{"task-a", "task-b"}, "boom")
	require.NoError(t, err)
	err = MessagingReportFailure(svc, "missing-chat", []string{"task"}, "boom")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "找不到真实聊天流")
	err = MessagingReportApprovalPending(svc, "chat-1", " rm -rf ", "", "chat-1", "")
	require.NoError(t, err)
	enqueuedMu.Lock()
	// 之前 2 次 agent_talk + 失败通知 + 审批通知
	require.GreaterOrEqual(t, len(enqueued), 4)
	last := enqueued[len(enqueued)-1]
	failure := enqueued[len(enqueued)-2]
	enqueuedMu.Unlock()
	assert.Equal(t, "chat-1", last.target)
	assert.Equal(t, "agent_relay", last.sourceKind)
	assert.Equal(t, AgentName+"等待人工审批", last.reason)
	assert.Contains(t, last.text, "[审批等待] "+AgentName)
	assert.Contains(t, last.text, "「rm -rf」")
	assert.Contains(t, last.text, "超过 1800s 未处理将自动取消本轮并释放队列")
	assert.Equal(t, "chat-1", failure.target)
	assert.Equal(t, AgentName+"执行失败", failure.reason)
	assert.Contains(t, failure.text, "[Agent 任务失败通知]")
	assert.Contains(t, failure.text, "task-a, task-b")
	assert.Contains(t, failure.text, "boom")

	// 服务异步执行失败：默认 failureReporter 必须投递失败通知。
	errSvc, errFixture := newAsyncServiceFixture(t, nil, func(req *RPCRequest, writer *FrameWriter) {
		msg, _ := NewRPCResponse(req.ID, map[string]any{})
		_ = msg
		if err := writer.WriteMessage(map[string]any{
			"jsonrpc": JSONRPCVersion,
			"id":      rpcIDValue(req.ID),
			"error":   map[string]any{"code": CodeInternalError, "message": "prompt failed"},
		}); err != nil {
			t.Errorf("写响应失败: %v", err)
		}
	}, nil)
	errSessions := newProviderTestSessions()
	errSvc.Provider().SetSessionDirectory(errSessions)
	var failureCalls [][4]any // target, sourceKind, text, reason
	var failureMu sync.Mutex
	errSvc.SetInternalTaskEnqueuer(func(target, sourceKind, text, reason string, images []*message.ImageComponent) (map[string]any, error) {
		failureMu.Lock()
		failureCalls = append(failureCalls, [4]any{target, sourceKind, text, reason})
		failureMu.Unlock()
		return map[string]any{}, nil
	})
	require.NoError(t, errSvc.Start(context.Background()))
	errAgent, err := errSvc.RequireAgent()
	require.NoError(t, err)
	taskID, err = errAgent.Enqueue("fail me", nil, "user", "chat-1", "")
	require.NoError(t, err)
	waitUntil(t, 3*time.Second, func() bool {
		failureMu.Lock()
		defer failureMu.Unlock()
		return len(failureCalls) >= 1
	}, "异步失败未投递失败通知")
	failureMu.Lock()
	failureCall := failureCalls[0]
	failureMu.Unlock()
	assert.Equal(t, "chat-1", failureCall[0])
	assert.Equal(t, "agent_relay", failureCall[1])
	assert.Contains(t, anyToString(failureCall[2]), "[Agent 任务失败通知]")
	assert.Contains(t, anyToString(failureCall[2]), taskID)
	assert.Contains(t, anyToString(failureCall[2]), "prompt failed")
	assert.Equal(t, AgentName+"执行失败", failureCall[3])
	_ = errSvc.Stop(context.Background())
	assert.NotNil(t, errFixture)

	// 恢复服务清理。
	_, _ = svc.Control("resume")
}

func TestToolMCPServerHTTPProtocolAndAuth(t *testing.T) {
	svc, _ := newAsyncServiceFixture(t, nil, func(req *RPCRequest, writer *FrameWriter) {
		respondStopReason(writer, req, "end_turn")
	}, nil)
	sessions := newProviderTestSessions()
	svc.Provider().SetSessionDirectory(sessions)
	var internalCalls int
	var internalMu sync.Mutex
	svc.SetInternalTaskEnqueuer(func(target, sourceKind, text, reason string, images []*message.ImageComponent) (map[string]any, error) {
		internalMu.Lock()
		internalCalls++
		internalMu.Unlock()
		return map[string]any{"queued": true}, nil
	})
	require.NoError(t, svc.Start(context.Background()))

	mcp := NewToolMCPServer([]MCPToolProvider{svc.Provider()}, AgentID, 2*time.Second, 0)
	mount, err := mcp.Start(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "http", mount["type"])
	assert.Equal(t, "maibot-agent", mount["name"])
	url := stringValueOrEmpty(mount["url"])
	require.Contains(t, url, "http://127.0.0.1:")
	require.True(t, strings.HasSuffix(url, "/mcp"))
	assert.Greater(t, mcp.Port(), 0)
	headers := toMapSlice(mount["headers"])
	require.Len(t, headers, 1)
	assert.Equal(t, "Authorization", headers[0]["name"])
	assert.Equal(t, "Bearer "+mcp.Token(), headers[0]["value"])

	doRequest := func(method, targetURL, token string, body any, hostOverride string) (*http.Response, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			data, marshalErr := json.Marshal(body)
			require.NoError(t, marshalErr)
			reader = bytes.NewReader(data)
		}
		req, reqErr := http.NewRequest(method, targetURL, reader)
		require.NoError(t, reqErr)
		if token != "" {
			req.Header.Set("Authorization", token)
		}
		if hostOverride != "" {
			req.Host = hostOverride
		}
		resp, respErr := http.DefaultClient.Do(req)
		require.NoError(t, respErr)
		raw, readErr := io.ReadAll(resp.Body)
		require.NoError(t, readErr)
		_ = resp.Body.Close()
		return resp, raw
	}
	authHeader := "Bearer " + mcp.Token()

	// 未授权 / 错误令牌 / Host 校验 / GET 405。
	resp, _ := doRequest(http.MethodPost, url, "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}, "")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp, _ = doRequest(http.MethodPost, url, "Bearer wrong", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}, "")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp, _ = doRequest(http.MethodPost, url, authHeader, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}, "evil.example:80")
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp, _ = doRequest(http.MethodGet, url, authHeader, nil, "")
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	assert.Equal(t, "POST", resp.Header.Get("Allow"))

	// initialize。
	resp, raw := doRequest(http.MethodPost, url, authHeader, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{},
	}, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("Content-Type"), "application/json")
	var initResp map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&initResp))
	assert.Equal(t, "2.0", initResp["jsonrpc"])
	resultMap, _ := initResp["result"].(map[string]any)
	assert.Equal(t, MCPProtocolVersion, resultMap["protocolVersion"])
	serverInfo, _ := resultMap["serverInfo"].(map[string]any)
	assert.Equal(t, "maibot-agent", serverInfo["name"])

	// 通知请求：202 无正文。
	resp, raw = doRequest(http.MethodPost, url, authHeader, map[string]any{
		"jsonrpc": "2.0", "method": "notifications/initialized",
	}, "")
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	assert.Empty(t, raw)

	// tools/list。
	resp, raw = doRequest(http.MethodPost, url, authHeader, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list",
	}, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var listResp map[string]any
	require.NoError(t, json.Unmarshal(raw, &listResp))
	listResult := listResp["result"].(map[string]any)
	toolsList := toMapSlice(listResult["tools"])
	require.Len(t, toolsList, 6)
	toolNames := map[string]bool{}
	for _, tool := range toolsList {
		toolNames[stringValueOrEmpty(tool["name"])] = true
		assert.NotNil(t, tool["inputSchema"])
	}
	assert.True(t, toolNames["agent_talk"])
	assert.True(t, toolNames["agent_reset_session"])
	assert.True(t, toolNames["agent_recent"])

	// tools/call agent_chats。
	resp, raw = doRequest(http.MethodPost, url, authHeader, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "agent_chats", "arguments": map[string]any{}},
	}, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var callResp map[string]any
	require.NoError(t, json.Unmarshal(raw, &callResp))
	callResult := callResp["result"].(map[string]any)
	assert.Equal(t, false, callResult["isError"])
	content := toMapSlice(callResult["content"])
	require.Len(t, content, 1)
	assert.Equal(t, "text", content[0]["type"])
	assert.Contains(t, stringValueOrEmpty(content[0]["text"]), "chat-1")
	structured, _ := callResult["structuredContent"].(map[string]any)
	require.Len(t, toMapSlice(structured["chats"]), 2)

	// tools/call agent_talk（MCP 调用方是受信任 Agent 会话）走内部任务通道。
	resp, raw = doRequest(http.MethodPost, url, authHeader, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name":      "agent_talk",
			"arguments": map[string]any{"text": "from mcp", "target": "chat-1"},
		},
	}, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var talkResp map[string]any
	require.NoError(t, json.Unmarshal(raw, &talkResp))
	talkResult := talkResp["result"].(map[string]any)
	assert.Equal(t, false, talkResult["isError"])
	internalMu.Lock()
	assert.Equal(t, 1, internalCalls)
	internalMu.Unlock()

	// tools/call 未知/失败工具 ⇒ isError=true。
	resp, raw = doRequest(http.MethodPost, url, authHeader, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": "nope", "arguments": map[string]any{}},
	}, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var unknownResp map[string]any
	require.NoError(t, json.Unmarshal(raw, &unknownResp))
	unknownResult := unknownResp["result"].(map[string]any)
	assert.Equal(t, true, unknownResult["isError"])
	assert.Contains(t, stringValueOrEmpty(toMapSlice(unknownResult["content"])[0]["text"]), "未知工具：nope")

	// 未知方法 / 无效 JSON。
	resp, raw = doRequest(http.MethodPost, url, authHeader, map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "unknown/method",
	}, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var methodResp map[string]any
	require.NoError(t, json.Unmarshal(raw, &methodResp))
	errObj := methodResp["error"].(map[string]any)
	assert.Equal(t, float64(CodeMethodNotFound), errObj["code"])
	resp, _ = doRequest(http.MethodPost, url, authHeader, "not-json-object", "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	// 非受信任 sessionID 的 MCP 工具列表只暴露聊天工具。
	untrusted := NewToolMCPServer([]MCPToolProvider{svc.Provider()}, "chat-1", 2*time.Second, 0)
	uMount, err := untrusted.Start(context.Background())
	require.NoError(t, err)
	tools, err := svc.Provider().MCPListTools(context.Background(), "chat-1")
	require.NoError(t, err)
	require.Len(t, tools, 3)
	for _, tool := range tools {
		assert.NotEqual(t, "agent_reset_session", tool["name"])
		assert.NotEqual(t, "agent_chats", tool["name"])
	}
	assert.NoError(t, untrusted.Close(context.Background()))
	_ = uMount

	// Close 幂等并关闭服务。
	require.NoError(t, mcp.Close(context.Background()))
	assert.Equal(t, 0, mcp.Port())
	assert.Nil(t, mcp.Mount())
	require.NoError(t, mcp.Close(context.Background()))
	_ = svc.Stop(context.Background())
}
