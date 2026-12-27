package maisaka

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// TestDeferredCatalogRemovesUnavailablePluginTools 验证 deferred 目录会随来源收缩。
//
// 插件运行时可以卸载插件或按会话停用工具；目录同步若只 Register 而不移除旧项，
// 模型仍会搜到已经不可用的声明，tool_call 也会把陈旧 schema 当成当前契约。
func TestDeferredCatalogRemovesUnavailablePluginTools(t *testing.T) {
	weatherSource, invoked := newPluginToolSource(t, []pluginToolFixture{{
		name:        "weather",
		description: "查询指定城市的天气",
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"city": map[string]any{"type": "string"},
			},
		},
		result: map[string]any{"temperature": 26},
	}})
	emptySource, _ := newPluginToolSource(t, nil)
	currentSource := weatherSource
	pluginruntime.SetActiveToolProviderResolver(func() *pluginruntime.ToolProviderSource {
		return currentSource
	})
	defer pluginruntime.SetActiveToolProviderResolver(nil)

	rt := NewRuntime(RuntimeOptions{SessionID: "session-catalog-shrink"})
	initialSurface := pluginToolNames(rt.allToolOptions())
	require.True(t, initialSurface["tool_search"])
	require.True(t, initialSurface["tool_call"])
	initialSearch := rt.executeBuiltinTool(context.Background(), "tool_search", map[string]any{
		"query": "weather",
	})
	require.Contains(t, initialSearch, "demo.weather")

	// 模拟插件运行时热卸载：同一个 Runtime 再次同步时来源已经没有任何工具。
	currentSource = emptySource
	shrunkSurface := pluginToolNames(rt.allToolOptions())
	assert.True(t, shrunkSurface["tool_search"], "外部来源清空后仍应能检索内置 deferred 工具")
	assert.True(t, shrunkSurface["tool_call"], "外部来源清空后仍应能调用内置 deferred 工具")
	builtinSearch := rt.executeBuiltinTool(context.Background(), "tool_search", map[string]any{
		"query": "view_forward_message",
	})
	assert.Contains(t, builtinSearch, "view_forward_message", "快照收缩不得误删内置 deferred 工具")

	searchOut := rt.executeBuiltinTool(context.Background(), "tool_search", map[string]any{
		"query": "weather",
	})
	assert.NotContains(t, searchOut, "demo.weather", "已卸载工具不得残留在 deferred 目录")
	assert.Contains(t, searchOut, "未找到匹配")

	callOut := rt.executeBuiltinTool(context.Background(), "tool_call", map[string]any{
		"name":      "demo.weather",
		"arguments": map[string]any{"city": "北京"},
	})
	assert.Contains(t, callOut, "不在 deferred 目录")
	assert.Empty(t, *invoked, "已卸载工具不得经陈旧目录项派发")
}
