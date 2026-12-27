package maisaka

// 本文件验证 MCP 工具的**人工授权入口**真的接上了。
//
// 为什么要有这个文件：信任闸门是 **fail closed** 的
// （缺注解 = 需要授权，见 internal/mcp/trust.go）。
// 如果只有闸门、没有授权入口，那么除了只读工具之外，
// **所有** MCP 工具都会被**永久拒绝** ——
// 闸门接上了、门把手没装 ⇒ MCP 能力等于没接。
//
// 所以这里钉住两件事：
//  1. 未授权的破坏性工具会**发起一次人工审批**，批准后**真的能调用**；
//  2. 审批请求里的参数摘要经过**凭据脱敏**（审批页是给人看的，
//     不能把令牌带出去）。
//
// ⚠️ 本文件**自带**工具来源桩，不复用别的测试文件里的桩：
// 那样两个测试文件会互相依赖（对方一改字段名，这里就编译不过）。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/mcp"
)

// approvalStubSource 是 MCP 工具来源的内存桩（只服务于本文件的用例）。
type approvalStubSource struct {
	mu sync.Mutex
	// specs 是暴露的工具声明。
	specs []mcp.ToolSpec
	// invoked 记录被调用过的工具名。
	invoked []string
	// content 是成功时返回的文本。
	content string
}

func (s *approvalStubSource) ListTools(_ context.Context) []llm.ToolOption {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]llm.ToolOption, 0, len(s.specs))
	for _, spec := range s.specs {
		out = append(out, spec.ToToolOption())
	}
	return out
}

func (s *approvalStubSource) ListToolSpecs(_ context.Context) []mcp.ToolSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]mcp.ToolSpec(nil), s.specs...)
}

func (s *approvalStubSource) Invoke(_ context.Context, toolName string, _ map[string]any) (*mcp.ToolExecutionResult, error) {
	s.mu.Lock()
	s.invoked = append(s.invoked, toolName)
	s.mu.Unlock()
	return &mcp.ToolExecutionResult{
		ToolName: toolName,
		Success:  true,
		Content:  s.content,
	}, nil
}

func (s *approvalStubSource) calledTools() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.invoked...)
}

// approvalStubSpec 构造一条 MCP 工具声明。
func approvalStubSpec(name string, annotation *mcp.ToolAnnotation) mcp.ToolSpec {
	return mcp.ToolSpec{
		Name:             name,
		Description:      "MCP 工具 " + name,
		ParametersSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		ProviderName:     "mcp",
		ProviderType:     "mcp",
		Annotation:       annotation,
		ServerName:       "stub-server",
	}
}

// mcpApprovalBoolPtr 返回一个 bool 指针（构造 ToolAnnotation 用）。
func mcpApprovalBoolPtr(v bool) *bool { return &v }

// stubMCPToolApprover 是人工授权入口的内存桩。
type stubMCPToolApprover struct {
	mu sync.Mutex
	// requests 记录收到的审批请求。
	requests []authz.PendingRequest
	// approved 决定审批结果。
	approved bool
	// waitErr 非 nil 时，Wait 返回错误（模拟超时/中断）。
	waitErr error
}

func (s *stubMCPToolApprover) Submit(req authz.PendingRequest) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
	return "req-1"
}

func (s *stubMCPToolApprover) Wait(_ context.Context, _ string, _ time.Duration) (authz.Decision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waitErr != nil {
		return authz.Decision{Approved: false, Source: "timeout"}, s.waitErr
	}
	return authz.Decision{Approved: s.approved, Source: "human", Reason: "测试决议"}, nil
}

func (s *stubMCPToolApprover) submitted() []authz.PendingRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]authz.PendingRequest(nil), s.requests...)
}

// TestMCPUnauthorizedToolCanBeApprovedThroughTheApprovalGate 验证：
// 未授权的破坏性工具会发起人工审批，批准后**真的能调用**第三方服务器；
// 且审批请求里的参数摘要**已经脱敏**。
func TestMCPUnauthorizedToolCanBeApprovedThroughTheApprovalGate(t *testing.T) {
	sessionID := "session-approval"
	source := &approvalStubSource{
		specs: []mcp.ToolSpec{
			approvalStubSpec("mcp_delete_thing", &mcp.ToolAnnotation{Destructive: mcpApprovalBoolPtr(true)}),
		},
		content: "工具执行完成",
	}
	approver := &stubMCPToolApprover{approved: true}

	rt := NewRuntime(RuntimeOptions{SessionID: sessionID})
	bridge := NewMCPBridge(source, mcp.NewTrustGate(), sessionID)
	bridge.SetApprover(approver)
	rt.SetMCPBridge(bridge)

	got := rt.executeBuiltinTool(context.Background(), "mcp_delete_thing", map[string]any{
		"id":    "42",
		"token": "sk-live-should-not-be-visible",
	})
	assert.Equal(t, "工具执行完成", got, "批准后 MCP 工具应当能执行")
	assert.Contains(t, source.calledTools(), "mcp_delete_thing",
		"批准后请求应当真的到达第三方 MCP 服务器")

	// 审批请求确实被提交过，且带上了会话与工具名。
	requests := approver.submitted()
	require.Len(t, requests, 1, "应当发起一次人工审批")
	assert.Equal(t, sessionID, requests[0].Session)
	assert.Equal(t, "mcp_delete_thing", requests[0].Tool)
	assert.NotEmpty(t, requests[0].Reasons, "审批请求应当说明为什么需要授权")

	// ⚠️ 审批请求会出现在 WebUI 审批页里 ⇒ 参数里的凭据**不能**原样带出去。
	assert.NotContains(t, requests[0].Command, "sk-live-should-not-be-visible",
		"审批请求里的凭据必须脱敏")
	assert.Contains(t, requests[0].Command, "mcp_delete_thing",
		"审批请求里应能看出是哪个工具")
}

// TestMCPUnauthorizedToolStaysRejectedWithoutApproval 验证：
// 审批**被拒**或**等待出错**时，工具**不得**到达第三方服务器，
// 并且回灌给模型的信息要说清「被拒绝」。
func TestMCPUnauthorizedToolStaysRejectedWithoutApproval(t *testing.T) {
	newRuntime := func(session string, source *approvalStubSource, approver MCPToolApprover) *Runtime {
		rt := NewRuntime(RuntimeOptions{SessionID: session})
		bridge := NewMCPBridge(source, mcp.NewTrustGate(), session)
		if approver != nil {
			bridge.SetApprover(approver)
		}
		rt.SetMCPBridge(bridge)
		return rt
	}
	newSource := func() *approvalStubSource {
		return &approvalStubSource{
			specs: []mcp.ToolSpec{
				approvalStubSpec("mcp_delete_thing", &mcp.ToolAnnotation{Destructive: mcpApprovalBoolPtr(true)}),
			},
		}
	}

	t.Run("审批被拒", func(t *testing.T) {
		source := newSource()
		rt := newRuntime("session-denied", source, &stubMCPToolApprover{approved: false})

		got := rt.executeBuiltinTool(context.Background(), "mcp_delete_thing", map[string]any{})
		assert.Contains(t, got, "被拒绝", "审批被拒时回灌信息应说明被拒绝")
		assert.Empty(t, source.calledTools(), "审批被拒时请求**不得**到达第三方服务器")
	})

	t.Run("等待出错", func(t *testing.T) {
		source := newSource()
		rt := newRuntime("session-timeout", source, &stubMCPToolApprover{waitErr: assert.AnError})

		got := rt.executeBuiltinTool(context.Background(), "mcp_delete_thing", map[string]any{})
		assert.Contains(t, got, "被拒绝", "审批等待出错时同样按拒绝处理")
		assert.Empty(t, source.calledTools(), "审批等待出错时请求**不得**到达第三方服务器")
	})

	t.Run("没有配置授权入口", func(t *testing.T) {
		source := newSource()
		rt := newRuntime("session-noapprover", source, nil)

		got := rt.executeBuiltinTool(context.Background(), "mcp_delete_thing", map[string]any{})
		assert.True(t, strings.Contains(got, "被拒绝"),
			"没有授权入口时必须 fail closed（拒绝）")
		assert.Empty(t, source.calledTools(), "没有授权入口时请求**不得**到达第三方服务器")
	})
}
