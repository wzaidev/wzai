package agent

// 本文件覆盖旧版 contracts.Tool 包装（AgentToolProvider.Tools/RegisterTools）
// 接入带调用方上下文的 rich provider：
//   - Tools 暴露 6 个 v1.5 Agent 工具，声明与 rich 定义一致；
//   - 缺少调用方上下文 fail closed；
//   - 支持 WithAgentToolContext 注入完整上下文与 authz.WithSessionKey 回退；
//   - agent_talk 走 rich MessagingTell（真实流程/排队/scope），不再走旧 EnqueueRelay；
//   - 白名单、群聊重置限制与 agent_chats/agent_recent 均按 rich provider 执行。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
)

func TestLegacyContractsToolsBridgeToRichProvider(t *testing.T) {
	svc, _ := newAsyncServiceFixture(t, func(c *config.AgentConfig) {
		c.AllowUsers = []string{"qq:u1"}
		c.AllowGroups = []string{"qq:g1"}
	}, func(req *RPCRequest, writer *FrameWriter) {
		respondStopReason(writer, req, "end_turn")
	}, nil)
	sessions := newProviderTestSessions()
	svc.Provider().SetSessionDirectory(sessions)
	require.NoError(t, svc.Start(context.Background()))
	provider := svc.Provider()

	tools := provider.Tools()
	require.Len(t, tools, 6)
	byName := make(map[string]contracts.Tool, len(tools))
	for _, tool := range tools {
		byName[tool.Name()] = tool
	}
	// 声明与 rich provider 定义一致。
	trustedSpecs := provider.ListToolSpecsFor(&AgentToolContext{SessionID: AgentID})
	require.Len(t, trustedSpecs, 6)
	for _, spec := range trustedSpecs {
		name := stringValueOrEmpty(spec["name"])
		tool, ok := byName[name]
		require.True(t, ok, "Tools 缺少 %s", name)
		assert.Equal(t, stringValueOrEmpty(spec["description"]), tool.Description())
		specSchema, _ := spec["inputSchema"].(map[string]any)
		assert.Equal(t, marshalToolResult(specSchema), marshalToolResult(tool.Parameters()), "工具 %s schema 应与 rich 定义一致", name)
	}
	talkTool := byName["agent_talk"]
	require.NotNil(t, talkTool)
	talkSchema := talkTool.Parameters()
	assert.Equal(t, false, talkSchema["additionalProperties"])
	props, _ := talkSchema["properties"].(map[string]any)
	assert.Contains(t, props, "images")
	assert.Contains(t, props, "target")
	assert.Contains(t, props, "text")

	// 缺少调用方上下文 fail closed。
	_, err := talkTool.Execute(context.Background(), map[string]any{"text": "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "可信执行上下文")

	// 白名单拒绝。
	deniedCtx := WithAgentToolContext(context.Background(), &AgentToolContext{
		SessionID: "chat-2", Platform: "qq", UserID: "u2",
	})
	_, err = talkTool.Execute(deniedCtx, map[string]any{"text": "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "没有指挥外接 Agent 的权限")

	// authz.WithSessionKey 回退：可信 Agent 自身会话可执行 agent_status 并返回 rich 同结果。
	statusTool := byName["agent_status"]
	require.NotNil(t, statusTool)
	statusByFallback, err := statusTool.Execute(authz.WithSessionKey(context.Background(), AgentID), nil)
	require.NoError(t, err)
	trustedResult, err := provider.InvokeTool(context.Background(), &AgentToolContext{SessionID: AgentID}, "agent_status", nil)
	require.NoError(t, err)
	assert.Equal(t, marshalToolResult(trustedResult), marshalToolResult(statusByFallback))

	// 普通聊天 agent_talk 走 rich MessagingTell：暂停仅入队并返回 scope/queue 信息。
	_, err = svc.Control("pause")
	require.NoError(t, err)
	callerCtx := WithAgentToolContext(context.Background(), &AgentToolContext{
		SessionID: "chat-1", Platform: "qq", UserID: "u1",
	})
	resultRaw, err := talkTool.Execute(callerCtx, map[string]any{"text": "来自旧契约工具"})
	require.NoError(t, err)
	result, ok := resultRaw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, result["delivered"])
	assert.Equal(t, AgentID, result["target"])
	assert.Equal(t, AgentName, result["name"])
	assert.Equal(t, "chat-1", result["scope_key"])
	assert.Equal(t, true, result["queued"])
	assert.Equal(t, true, result["paused"])
	assert.NotEmpty(t, result["task_id"])
	assert.NotEmpty(t, result["relay_id"])
	agent, err := svc.RequireAgent()
	require.NoError(t, err)
	inbox := agent.inboxSnapshot()
	require.Len(t, inbox, 1)
	assert.Equal(t, "chat-1", stringValueOrEmpty(inbox[0]["reply_to"]))

	// 群聊上下文禁止通过对话重置会话；agent_chats/agent_recent 使用注入的调用上下文。
	resetTool := byName["agent_reset_session"]
	require.NotNil(t, resetTool)
	groupCtx := WithAgentToolContext(context.Background(), &AgentToolContext{
		SessionID: "chat-g", Platform: "qq", GroupID: "g1", IsGroupChat: true,
	})
	_, err = resetTool.Execute(groupCtx, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "群聊或未显式授权的私聊不支持")

	trustedCtx := WithAgentToolContext(context.Background(), &AgentToolContext{SessionID: AgentID})
	chatsTool := byName["agent_chats"]
	require.NotNil(t, chatsTool)
	chatsRaw, err := chatsTool.Execute(trustedCtx, nil)
	require.NoError(t, err)
	chatsMap, _ := chatsRaw.(map[string]any)
	chatsList, _ := chatsMap["chats"].([]map[string]any)
	require.Len(t, chatsList, 2)
	assert.Equal(t, "chat-1", stringValueOrEmpty(chatsList[0]["session_id"]))
	recentTool := byName["agent_recent"]
	require.NotNil(t, recentTool)
	recentRaw, err := recentTool.Execute(trustedCtx, map[string]any{"target": "chat-1", "limit": 3})
	require.NoError(t, err)
	recentMap, _ := recentRaw.(map[string]any)
	assert.Equal(t, "消息A\n消息B", recentMap["messages"])
	sessions.mu.Lock()
	limits := append([]int(nil), sessions.recentLimits...)
	sessions.mu.Unlock()
	assert.Equal(t, []int{3}, limits)
	_, err = json.Marshal(recentRaw)
	require.NoError(t, err)
}
