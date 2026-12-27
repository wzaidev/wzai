package maisaka

// 本文件钉住「**外接 Agent 的工具必须出现在模型的工具面里**」✓ ——
//
// ⚠️ 这是一个**真缺陷**（本轮修的）✓：
// `internal/agent` 的 `AgentToolProvider` 写好了 4 个工具
// （agent_talk / agent_status / agent_chats / agent_recent）✓，
// `RegisterTools` 也实现了 ✓，但**全仓只有测试调用它** ✓ ⇒
// 工具**从来没有进过模型的工具清单** ✗✗ ⇒
// 外接 Agent 的子进程起来了，**但模型永远看不到这些工具** ✗
// ⇒ 整个 ACP 特性对模型而言**完全不存在** ✗✗。
//
// ⇒ 现在：app 层注入 ✓（`wiring.agentToolMapRaw` ✓）→
// runtime 存起来 ✓（`SetAgentTools` ✓）→ 清单里暴露 ✓（`allToolOptions` ✓）。
//
// ⚠️ **可见性口径**：与电脑沙盒一致 ⇒ **仅 admin 会话可见** ✓
// （`agent_talk` 能把消息递进**外部程序** ⇒ 不该对普通用户开放 ✓）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/agent"
	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/contracts"
)

// stubAgentTool 是一个最小的外接 Agent 工具桩。
type stubAgentTool struct {
	name string
}

func (s *stubAgentTool) Name() string { return s.name }

func (s *stubAgentTool) Description() string { return "测试用外接 Agent 工具" }

func (s *stubAgentTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func (s *stubAgentTool) Execute(context.Context, map[string]any) (any, error) {
	return map[string]any{"ok": true}, nil
}

// TestAgentToolsAppearInAdminToolSurface 验证：
// 外接 Agent 的工具**出现在 admin 会话的工具清单里** ✓
// （以前它们**永远不在** ✗ —— 整个 ACP 特性对模型不可见 ✗✗）。
func TestAgentToolsAppearInAdminToolSurface(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-agent-tools"})
	// 没有 policy 时 isAdmin 为 true ✓（与电脑沙盒同口径 ✓）。
	rt.SetAgentTools(map[string]contracts.Tool{
		"agent_talk":   &stubAgentTool{name: "agent_talk"},
		"agent_status": &stubAgentTool{name: "agent_status"},
	})

	specs := rt.allToolOptions()
	require.NotEmpty(t, specs, "工具清单不应为空")
	assert.True(t, hasTool(specs, "agent_talk"),
		"外接 Agent 的 agent_talk 必须在工具清单里（否则模型永远调不到外接 Agent）")
	assert.True(t, hasTool(specs, "agent_status"),
		"外接 Agent 的 agent_status 必须在工具清单里")
}

// TestAgentToolsAreHiddenFromNonAdminSessions 验证：
// 非 admin 会话**看不到**外接 Agent 的工具 ✓ ——
// （`agent_talk` 能把消息递进外部程序 ⇒ 不该对普通用户开放 ✓）。
//
// ⚠️ **同时钉住「不该被拦的」** ✓：admin 会话仍然看得到 ✓（见上一条用例 ✓）⇒
// 防止有人把闸门「装过头」⇒ 变成一律拦住 ✗。
func TestAgentToolsAreHiddenFromNonAdminSessions(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-agent-tools-user"})
	policy := authz.NewPolicy()
	rt.SetAuthzPolicy(policy)
	// 当前主体是普通用户 ⇒ isAdmin 为 false ✓。
	rt.UpdatePrincipal("qq", "u1", "session-agent-tools-user", false)
	rt.SetAgentTools(map[string]contracts.Tool{
		"agent_talk":   &stubAgentTool{name: "agent_talk"},
		"agent_status": &stubAgentTool{name: "agent_status"},
	})

	specs := rt.allToolOptions()
	assert.False(t, hasTool(specs, "agent_talk"),
		"普通用户不该看到外接 Agent 的工具（agent_talk 能把消息递进外部程序）")
	assert.False(t, hasTool(specs, "agent_status"),
		"普通用户不该看到外接 Agent 的工具")
}

// TestAgentToolIsExecutable 验证：
// 注入的外接 Agent 工具**真的能被执行** ✓（不只是出现在清单里 ✓）。
//
// ⚠️ 以前**没有执行路径** ✗ ⇒ 即使清单里出现了工具名，
// `runBuiltinTool` 也会落到「工具不存在或未启用」✗ ⇒ 模型白转一圈 ✗。
func TestAgentToolIsExecutable(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-agent-exec"})
	rt.SetAgentTools(map[string]contracts.Tool{
		"agent_status": &stubAgentTool{name: "agent_status"},
	})

	out := rt.runBuiltinTool(context.Background(), "agent_status", map[string]any{})
	assert.Contains(t, out, `"ok": true`,
		"注入的外接 Agent 工具必须能被真正执行（以前没有执行路径）")

	// 未注册的工具名仍然要明确失败 ✓（不能因为新增了 Agent 分支就放行一切 ✗）。
	out = rt.runBuiltinTool(context.Background(), "agent_not_registered", map[string]any{})
	assert.Contains(t, out, "不存在或未启用",
		"未注册的工具名必须仍然明确失败")
}

type capturingAgentTool struct {
	got *agent.AgentToolContext
}

func (c *capturingAgentTool) Name() string        { return "agent_status" }
func (c *capturingAgentTool) Description() string { return "捕获调用上下文" }
func (c *capturingAgentTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (c *capturingAgentTool) Execute(ctx context.Context, _ map[string]any) (any, error) {
	c.got = agent.AgentToolContextFrom(ctx)
	return map[string]any{"ok": true}, nil
}

// TestAgentToolCallCarriesCallerContext 验证 executeAgentTool 把当前会话/平台/
// 最新 principal/user/群信息注入 context，供旧版 contracts.Tool 桥接 rich provider。
func TestAgentToolCallCarriesCallerContext(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{
		SessionID:   "session-agent-ctx",
		Platform:    "qq",
		UserID:      "stale-user",
		GroupID:     "g1",
		IsGroupChat: true,
	})
	rt.UpdatePrincipal("qq", "u1", "session-agent-ctx", false)
	capture := &capturingAgentTool{}
	rt.SetAgentTools(map[string]contracts.Tool{"agent_status": capture})

	out := rt.runBuiltinTool(context.Background(), "agent_status", map[string]any{})
	assert.Contains(t, out, `"ok": true`)
	require.NotNil(t, capture.got, "旧版工具应收到调用方上下文")
	assert.Equal(t, "session-agent-ctx", capture.got.SessionID)
	assert.Equal(t, "qq", capture.got.Platform)
	assert.Equal(t, "u1", capture.got.UserID, "应优先使用最新 principal 的用户 ID")
	assert.Equal(t, "g1", capture.got.GroupID)
	assert.True(t, capture.got.IsGroupChat)
}
