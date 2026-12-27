package maisaka

// 本文件验证 MCP 工具真正接进了 agent 的工具面与执行路径。
//
// 覆盖三件事：
//  1. MCP 工具出现在 allToolOptions 里；MCP 不可用时**不出现**
//     （不给模型一个永远调不通的工具）。
//  2. 信任闸门真的生效：未授权的破坏性工具**被拒**，授权后可调用。
//  3. MCP 调用失败按既有格式回灌给模型（不吞掉错误）。

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/mcp"
)

// stubMCPToolSource 是 MCP 工具来源的内存桩。
//
// 它实现 MCPToolSource，因此可以直接喂给 MCPBridge —— 测试不需要真的
// 起一个 MCP 子进程（那会让这个包的测试慢到不可接受）。
type stubMCPToolSource struct {
	mu sync.Mutex
	// specs 是暴露的工具声明。
	specs []mcp.ToolSpec
	// invokeErr 非 nil 时，Invoke 一律失败（模拟第三方服务器报错）。
	invokeErr error
	// failResult 为 true 时，Invoke 返回「不成功」的结果（而不是 error）。
	//
	// 刻意用 failResult 而不是 success：零值即为「成功」，
	// 这样别的测试文件构造这个桩时不必显式写 success: true。
	failResult bool
	// invoked 记录被调用过的工具名。
	invoked []string
	// content 是成功时返回的文本。
	content string
	// errorMessage 是「不成功」结果里带的错误文本。
	errorMessage string
}

func (s *stubMCPToolSource) ListTools(_ context.Context) []llm.ToolOption {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]llm.ToolOption, 0, len(s.specs))
	for _, spec := range s.specs {
		out = append(out, spec.ToToolOption())
	}
	return out
}

func (s *stubMCPToolSource) ListToolSpecs(_ context.Context) []mcp.ToolSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]mcp.ToolSpec(nil), s.specs...)
}

func (s *stubMCPToolSource) Invoke(_ context.Context, toolName string, _ map[string]any) (*mcp.ToolExecutionResult, error) {
	s.mu.Lock()
	s.invoked = append(s.invoked, toolName)
	err := s.invokeErr
	fail := s.failResult
	content := s.content
	errMsg := s.errorMessage
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &mcp.ToolExecutionResult{
		ToolName:     toolName,
		Success:      !fail,
		Content:      content,
		ErrorMessage: errMsg,
	}, nil
}

func (s *stubMCPToolSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.invoked)
}

func (s *stubMCPToolSource) calledTools() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.invoked...)
}

// mcpBoolPtr 返回一个 bool 指针（构造 ToolAnnotation 用）。
func mcpBoolPtr(v bool) *bool { return &v }

// stubMCPToolSpec 构造一条 MCP 工具声明。
func stubMCPToolSpec(name string, annotation *mcp.ToolAnnotation) mcp.ToolSpec {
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

// findMCPToolOption 在工具清单里找指定名字。
func findMCPToolOption(specs []llm.ToolOption, name string) (llm.ToolOption, bool) {
	for _, spec := range specs {
		if spec.Name == name {
			return spec, true
		}
	}
	return llm.ToolOption{}, false
}

// TestMCPToolsAppearInTheToolSurface 验证 MCP 工具接入后**不进**工具面，
// 而是进 deferred 可检索目录；且 MCP 不可用时目录也是空的。
//
// 子场景：
//
//	A. 有 MCP 服务且暴露了工具 → allToolOptions 里**看不到**它们，
//	   但 tool_search / tool_call 在清单里（找得到、调得动 ✓）；
//	B. 没有 MCP 服务 → allToolOptions 里**看不到**任何 MCP 工具
//	   （不给模型一个永远调不通的工具，否则模型会反复尝试、白烧轮次）；
//	C. 清单是**会话级快照** → 同一会话内反复取清单结果稳定
//	   （工具定义在 prompt 前缀里，每轮重建会击穿 prompt 缓存）。
func TestMCPToolsAppearInTheToolSurface(t *testing.T) {
	// ---- 子场景 A：有 MCP 服务，工具不进工具面，但可检索 ----
	t.Run("有MCP服务时工具不进工具面但可检索", func(t *testing.T) {
		source := &stubMCPToolSource{
			specs: []mcp.ToolSpec{
				stubMCPToolSpec("mcp_search_docs", &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)}),
				stubMCPToolSpec("mcp_delete_thing", &mcp.ToolAnnotation{Destructive: mcpBoolPtr(true)}),
			},
		}
		rt := NewRuntime(RuntimeOptions{SessionID: "session-surface"})
		rt.SetMCPBridge(NewMCPBridge(source, mcp.NewTrustGate(), "session-surface"))

		specs := rt.allToolOptions()
		// MCP 工具默认**不进**工具面：第三方服务器暴露的工具数量不可控，
		// 全部塞进工具定义块会把 prompt 前缀撑大（每多一个工具还击穿一次缓存）。
		_, ok := findMCPToolOption(specs, "mcp_search_docs")
		assert.False(t, ok, "MCP 工具默认不进工具面（改走 deferred 目录）")
		_, ok = findMCPToolOption(specs, "mcp_delete_thing")
		assert.False(t, ok, "MCP 工具默认不进工具面（改走 deferred 目录）")

		// 但检索与调用的入口必须在清单里 —— 否则模型找不到也调不到。
		_, ok = findMCPToolOption(specs, "tool_search")
		assert.True(t, ok, "有 deferred 来源时 tool_search 必须在工具面里")
		_, ok = findMCPToolOption(specs, "tool_call")
		assert.True(t, ok, "有 deferred 来源时 tool_call 必须在工具面里")
	})

	// ---- 子场景 B：MCP 不可用，工具不出现在清单里 ----
	t.Run("MCP不可用时工具不出现在工具面", func(t *testing.T) {
		// B1：完全没有注入桥接（没有 MCP 服务）。
		rt := NewRuntime(RuntimeOptions{SessionID: "session-none"})
		specs := rt.allToolOptions()
		for _, spec := range specs {
			assert.NotContains(t, spec.Name, "mcp_",
				"MCP 未接入时工具面里不应出现任何 MCP 工具")
		}

		// B2：接入了桥接，但源没有工具（MCP 服务器没连上 / 过滤掉了全部）。
		empty := &stubMCPToolSource{specs: nil}
		rt2 := NewRuntime(RuntimeOptions{SessionID: "session-empty"})
		rt2.SetMCPBridge(NewMCPBridge(empty, mcp.NewTrustGate(), "session-empty"))
		specs2 := rt2.allToolOptions()
		for _, spec := range specs2 {
			assert.NotContains(t, spec.Name, "mcp_",
				"MCP 没有可用工具时不应出现在工具面里")
		}
	})

	// ---- 子场景 C：清单是会话级快照（保 prompt 缓存前缀稳定） ----
	t.Run("工具清单是会话级快照", func(t *testing.T) {
		source := &stubMCPToolSource{
			specs: []mcp.ToolSpec{stubMCPToolSpec("mcp_search_docs", &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)})},
		}
		bridge := NewMCPBridge(source, mcp.NewTrustGate(), "session-snapshot")

		first := bridge.ToolOptions(context.Background())
		require.Len(t, first, 1)

		// 源侧的工具集合发生变化（有新的工具连上来了）。
		source.mu.Lock()
		source.specs = append(source.specs, stubMCPToolSpec("mcp_new_tool", &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)}))
		source.mu.Unlock()

		second := bridge.ToolOptions(context.Background())
		assert.Len(t, second, 1,
			"同一会话内工具清单应当是快照，不随源侧变化而重建（保 prompt 缓存前缀稳定）")
	})
}

// TestMCPExecutionRequiresTrustGate 验证信任闸门真的生效：
// 未授权的破坏性工具被**拒**、授权后可调用、失败按既有格式回灌。
func TestMCPExecutionRequiresTrustGate(t *testing.T) {
	sessionID := "session-trust"
	gate := mcp.NewTrustGate()
	source := &stubMCPToolSource{
		specs: []mcp.ToolSpec{
			// 只读工具：直通。
			stubMCPToolSpec("mcp_search_docs", &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)}),
			// 破坏性工具：需要授权。
			stubMCPToolSpec("mcp_delete_thing", &mcp.ToolAnnotation{Destructive: mcpBoolPtr(true)}),
			// 缺注解：fail closed，同样需要授权。
			stubMCPToolSpec("mcp_unknown_thing", nil),
		},
		content: "工具执行完成",
	}
	rt := NewRuntime(RuntimeOptions{SessionID: sessionID})
	bridge := NewMCPBridge(source, gate, sessionID)
	rt.SetMCPBridge(bridge)

	ctx := context.Background()

	// ---- 1. 只读工具直通 ----
	got := rt.executeBuiltinTool(ctx, "mcp_search_docs", map[string]any{"q": "x"})
	assert.Equal(t, "工具执行完成", got, "只读 MCP 工具应当直通执行")
	assert.Equal(t, []string{"mcp_search_docs"}, source.calledTools(),
		"只读工具应当真的到达 MCP 服务器")

	// ---- 2. 未授权的破坏性工具被拒 ----
	//
	// 这是「有闸门但没接线」与「闸门真的生效」的分水岭：
	// 如果闸门没接上，这里会**执行成功**，断言就会失败。
	got = rt.executeBuiltinTool(ctx, "mcp_delete_thing", map[string]any{})
	assert.Contains(t, got, "被拒绝", "未授权的破坏性 MCP 工具必须被拒绝")
	assert.Contains(t, got, "mcp_delete_thing", "拒绝信息应点名工具")
	assert.Equal(t, []string{"mcp_search_docs"}, source.calledTools(),
		"被拒绝的工具**不得**到达第三方 MCP 服务器")

	// ---- 3. 缺注解的工具同样 fail closed ----
	got = rt.executeBuiltinTool(ctx, "mcp_unknown_thing", map[string]any{})
	assert.Contains(t, got, "被拒绝", "缺注解的 MCP 工具必须 fail closed（缺注解不等于安全）")
	assert.Equal(t, []string{"mcp_search_docs"}, source.calledTools(),
		"缺注解的工具在未授权前不得到达第三方服务器")

	// ---- 4. 授权后可调用 ----
	bridge.AuthorizeTool("mcp_delete_thing")
	got = rt.executeBuiltinTool(ctx, "mcp_delete_thing", map[string]any{"id": "1"})
	assert.Equal(t, "工具执行完成", got, "授权后 MCP 工具应当可调用")
	assert.Contains(t, source.calledTools(), "mcp_delete_thing",
		"授权后请求应当真的到达第三方服务器")

	// ---- 5. 授权是会话级的：别的会话仍然被拒 ----
	otherSession := "session-other"
	otherBridge := NewMCPBridge(source, gate, otherSession)
	other := NewRuntime(RuntimeOptions{SessionID: otherSession})
	other.SetMCPBridge(otherBridge)
	before := source.callCount()
	got = other.executeBuiltinTool(ctx, "mcp_delete_thing", map[string]any{})
	assert.Contains(t, got, "被拒绝", "授权不应跨会话生效")
	assert.Equal(t, before, source.callCount(), "未授权会话的请求不得到达第三方服务器")

	// ---- 6. 会话结束清空授权（ResetSession 调用点） ----
	bridge.ResetSession()
	got = rt.executeBuiltinTool(ctx, "mcp_delete_thing", map[string]any{})
	assert.Contains(t, got, "被拒绝", "会话结束后授权应当失效")

	// ---- 7. MCP 调用报错时按既有格式回灌给模型 ----
	//
	// 既有约定（见 executeBuiltinTool）：失败转成「工具 X 执行失败：...」
	// 的文本回灌，而不是返回 error 被吞掉。
	failing := &stubMCPToolSource{
		specs:     []mcp.ToolSpec{stubMCPToolSpec("mcp_search_docs", &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)})},
		invokeErr: assert.AnError,
	}
	failRT := NewRuntime(RuntimeOptions{SessionID: "session-fail"})
	failRT.SetMCPBridge(NewMCPBridge(failing, mcp.NewTrustGate(), "session-fail"))
	got = failRT.executeBuiltinTool(ctx, "mcp_search_docs", nil)
	assert.Contains(t, got, "执行失败", "MCP 调用失败必须按既有格式回灌给模型")
	assert.Contains(t, got, "mcp_search_docs", "回灌信息应点名工具")
	assert.Contains(t, got, assert.AnError.Error(), "回灌信息应带上真实错误原因")

	// ---- 8. 服务器返回「不成功」的结果时同样回灌 ----
	failedResult := &stubMCPToolSource{
		specs:        []mcp.ToolSpec{stubMCPToolSpec("mcp_search_docs", &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)})},
		failResult:   true,
		errorMessage: "服务器返回：参数缺失",
	}
	failRT2 := NewRuntime(RuntimeOptions{SessionID: "session-fail2"})
	failRT2.SetMCPBridge(NewMCPBridge(failedResult, mcp.NewTrustGate(), "session-fail2"))
	got = failRT2.executeBuiltinTool(ctx, "mcp_search_docs", nil)
	assert.Contains(t, got, "执行失败", "MCP 返回失败结果时必须回灌给模型")
	assert.Contains(t, got, "参数缺失", "回灌信息应带上服务器给的原因")
}
