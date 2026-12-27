package maisaka

// 本文件验证 deferred 目录的端到端闭环：
//
//  1. MCP 工具**默认不进**工具面（第三方工具多起来会把 prompt 前缀撑爆）；
//     但通过 tool_search **搜得到**，而且搜到之后**真的调得动**
//     （搜 → 调 → 拿到结果）—— 否则就是功能净损失；
//  2. 没有 deferred 来源时，tool_search / tool_call **仍不进**清单
//     （给模型一个必然失败的工具，它会反复试、白烧轮次）。
//
// 对齐 Hermes 的做法：tools/tool_search.py:150-162（MCP 工具默认可延迟）
// + tools/tool_search_catalog.py:18-21（search / describe / call 桥接）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/mcp"
)

// deferredStubSpec 构造一条**带参数**的 MCP 工具声明。
//
// 带参数是为了验证"搜索结果里给出了参数说明" —— 模型要靠它拼 tool_call
// 的 arguments（否则搜到了也调不了）。
func deferredStubSpec(name string) mcp.ToolSpec {
	return mcp.ToolSpec{
		Name:        name,
		Description: "MCP 工具 " + name,
		ParametersSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "要查的内容"},
			},
			"required": []string{"query"},
		},
		ProviderName: "mcp",
		ProviderType: "mcp",
		Annotation:   &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)},
		ServerName:   "stub-server",
	}
}

// TestMCPToolsAreDiscoverableButNotAlwaysInPrompt 验证 MCP 工具"可发现、可调用，
// 但默认不进 prompt"。
func TestMCPToolsAreDiscoverableButNotAlwaysInPrompt(t *testing.T) {
	source := &stubMCPToolSource{
		specs:   []mcp.ToolSpec{deferredStubSpec("mcp_search_docs")},
		content: "MCP 检索结果：docs",
	}
	rt := NewRuntime(RuntimeOptions{SessionID: "session-deferred"})
	rt.SetMCPBridge(NewMCPBridge(source, mcp.NewTrustGate(), "session-deferred"))

	// ---- 1) 默认工具面里没有 MCP 工具，但有检索与调用的入口 ----
	specs := rt.allToolOptions()
	_, ok := findMCPToolOption(specs, "mcp_search_docs")
	assert.False(t, ok, "MCP 工具默认不进工具面（改走 deferred 目录）")
	_, ok = findMCPToolOption(specs, "tool_search")
	assert.True(t, ok, "有 deferred 来源时 tool_search 必须在工具面里")
	_, ok = findMCPToolOption(specs, "tool_call")
	assert.True(t, ok, "有 deferred 来源时 tool_call 必须在工具面里")

	ctx := context.Background()

	// ---- 2) tool_search 能搜到它，并给出可调用的名字与参数说明 ----
	searchOut := rt.executeBuiltinTool(ctx, "tool_search", map[string]any{"query": "search"})
	assert.Contains(t, searchOut, "mcp_search_docs", "tool_search 必须能搜到 MCP 工具")
	assert.Contains(t, searchOut, "tool_call", "搜索结果要告诉模型用 tool_call 调用")
	assert.Contains(t, searchOut, "query(string,必填)", "搜索结果要给出参数说明，模型才知道怎么拼参数")

	// ---- 3) 搜到之后真的调得动（端到端：搜 → 调 → 拿到结果）----
	callOut := rt.executeBuiltinTool(ctx, "tool_call", map[string]any{
		"name":      "mcp_search_docs",
		"arguments": map[string]any{"query": "docs"},
	})
	assert.Contains(t, callOut, "MCP 检索结果：docs", "tool_call 必须真的执行并把结果回灌给模型")
	assert.Equal(t, []string{"mcp_search_docs"}, source.calledTools(),
		"请求必须真的到达第三方 MCP 服务器")

	// ---- 4) 不在目录里的工具调不到（tool_call 不是万能入口）----
	missOut := rt.executeBuiltinTool(ctx, "tool_call", map[string]any{"name": "mcp_not_in_catalog"})
	assert.Contains(t, missOut, "不在 deferred 目录", "tool_call 只能调用目录里登记过的工具")
}

// TestToolSearchRemainsAvailableWithBuiltinDeferredTools 验证没有 MCP/插件来源时，
// 内置 view_forward_message 仍构成真实 deferred 来源，桥梁工具不是死声明。
func TestToolSearchRemainsAvailableWithBuiltinDeferredTools(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-no-external-source"})

	specs := rt.allToolOptions()
	names := pluginToolNames(specs)
	assert.True(t, names["tool_search"], "内置 deferred 工具需要检索入口")
	assert.True(t, names["tool_call"], "内置 deferred 工具需要调用入口")
	for _, spec := range specs {
		assert.NotContains(t, spec.Name, "mcp_",
			"没有 MCP 来源时工具面里不应出现任何 MCP 工具")
	}

	out := rt.executeBuiltinTool(context.Background(), "tool_search", map[string]any{
		"query": "view_forward_message",
	})
	require.Contains(t, out, "view_forward_message", "无外部来源时也必须能检索内置 deferred 工具")
}
