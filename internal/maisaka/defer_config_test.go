package maisaka

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// TestExplicitEmptyDeferListHidesBuiltinButKeepsExternal 复现 Hermes 口径：
// defer=[] 整体替换内置 curated 默认，但真实 MCP/插件工具仍默认可延迟。
func TestExplicitEmptyDeferListHidesBuiltinButKeepsExternal(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{
		SessionID:  "session-defer-empty",
		DeferTools: []string{},
	})
	surface := pluginToolNames(rt.allToolOptions())
	assert.False(t, surface["view_forward_message"], "defer=[] 不会让内置工具直接进 prompt")
	assert.False(t, surface["tool_search"], "没有外部来源且内置列表为空时不需要检索桥")
	assert.False(t, surface["tool_call"], "没有外部来源且内置列表为空时不需要调用桥")

	weatherSource, _ := newPluginToolSource(t, []pluginToolFixture{{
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
	pluginruntime.SetActiveToolProviderResolver(func() *pluginruntime.ToolProviderSource { return weatherSource })
	defer pluginruntime.SetActiveToolProviderResolver(nil)

	externalSurface := pluginToolNames(rt.allToolOptions())
	assert.False(t, externalSurface["demo.weather"], "外部工具仍默认不直接进 prompt")
	assert.True(t, externalSurface["tool_search"], "空 defer 名单不得覆盖 MCP/插件默认可延迟")
	assert.True(t, externalSurface["tool_call"], "空 defer 名单不得覆盖 MCP/插件默认可延迟")

	searchOut := rt.executeBuiltinTool(context.Background(), "tool_search", map[string]any{
		"query": "weather",
	})
	assert.Contains(t, searchOut, "demo.weather", "外部工具必须仍进入 deferred 目录")
}

// TestExplicitDeferListMovesCoreToolToCatalog 验证显式核心工具离开 prompt、
// 进入检索目录并可经 tool_call 调用。
func TestExplicitDeferListMovesCoreToolToCatalog(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{
		SessionID:  "session-defer-core",
		DeferTools: []string{"wait"},
	})
	surface := pluginToolNames(rt.allToolOptions())
	assert.False(t, surface["wait"], "显式 defer 的核心工具必须移出 prompt")
	assert.True(t, surface["tool_search"])
	assert.True(t, surface["tool_call"])

	out := rt.executeBuiltinTool(context.Background(), "tool_search", map[string]any{
		"query": "wait",
	})
	require.Contains(t, out, "wait")
	require.Contains(t, out, "tool_call")
}

// TestUnconfiguredDeferKeepsDefaults 钉住 nil 与显式 [] 的关键差异。
func TestUnconfiguredDeferKeepsDefaults(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-defer-default"})
	surface := pluginToolNames(rt.allToolOptions())
	assert.True(t, surface["wait"], "未配置名单时核心工具保持直接可用")
	assert.False(t, surface["view_forward_message"], "内置 deferred 仍不直接进 prompt")
	assert.True(t, surface["tool_search"])
	assert.True(t, surface["tool_call"])
}
