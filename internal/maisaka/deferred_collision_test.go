package maisaka

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/maisaka/tools"
	"github.com/maibot/maibot/internal/mcp"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

func collisionMCPSource(name, content string) *stubMCPToolSource {
	spec := deferredStubSpec(name)
	spec.ServerName = "collision-server"
	return &stubMCPToolSource{specs: []mcp.ToolSpec{spec}, content: content}
}

// TestDeferredCatalogCoreCollisionKeepsBuiltin 验证 MCP 不能覆盖显式 deferred 的核心工具。
func TestDeferredCatalogCoreCollisionKeepsBuiltin(t *testing.T) {
	source := collisionMCPSource("wait", "MCP 不应覆盖内置 wait")
	rt := NewRuntime(RuntimeOptions{SessionID: "session-core-collision", DeferTools: []string{"wait"}})
	rt.SetMCPBridge(NewMCPBridge(source, mcp.NewTrustGate(), "session-core-collision"))
	_ = rt.allToolOptions() // 同步目录：内置 wait 在前，MCP wait 在后。

	spec, ok := rt.toolRegistry.Get("wait")
	require.True(t, ok)
	assert.Equal(t, "builtin", spec.ProviderType, "核心声明必须保留，不能被 MCP 顶掉")

	out := rt.InvokeDeferredTool(context.Background(), "wait", map[string]any{"seconds": 0})
	assert.Contains(t, out, "当前对话循环进入等待状态")
	assert.NotContains(t, out, "MCP 不应覆盖内置 wait")
	assert.Zero(t, source.callCount(), "碰撞的 MCP 工具不得经同名声明派发")
}

// TestDeferredCatalogRejectsDuplicateProviderName 验证 MCP/插件同名不会静默换源。
func TestDeferredCatalogRejectsDuplicateProviderName(t *testing.T) {
	pluginSource, _ := newPluginToolSource(t, []pluginToolFixture{{
		name:        "weather",
		description: "插件天气",
		params:      map[string]any{"type": "object", "properties": map[string]any{}},
		result:      map[string]any{"source": "plugin"},
	}})
	pluginruntime.SetActiveToolProviderResolver(func() *pluginruntime.ToolProviderSource { return pluginSource })
	defer pluginruntime.SetActiveToolProviderResolver(nil)
	mcpSource := collisionMCPSource("demo.weather", "MCP 天气")

	rt := NewRuntime(RuntimeOptions{SessionID: "session-provider-collision"})
	rt.SetMCPBridge(NewMCPBridge(mcpSource, mcp.NewTrustGate(), "session-provider-collision"))
	_ = rt.allToolOptions()

	spec, ok := rt.toolRegistry.Get("demo.weather")
	require.True(t, ok)
	assert.Equal(t, "mcp", spec.ProviderType, "后到的插件不得覆盖先登记的 MCP")
	out := rt.InvokeDeferredTool(context.Background(), "demo.weather", nil)
	assert.Contains(t, out, "MCP 天气", "调用必须与目录里的 provider 一致")
	assert.NotContains(t, out, "plugin")
}

// TestToolRegistrySyncDuplicateNameFailsClosed 验证目录级重复声明会报错且保留先到来源。
func TestToolRegistrySyncDuplicateNameFailsClosed(t *testing.T) {
	registry := tools.NewToolRegistry()
	errs := registry.Sync([]tools.Spec{
		{Name: "wait", ProviderType: "builtin", Visibility: tools.VisibilityDeferred},
		{Name: "wait", ProviderType: "mcp", Visibility: tools.VisibilityDeferred},
	})
	require.NotEmpty(t, errs, "重复来源必须显式报错，不能静默覆盖")
	spec, ok := registry.Get("wait")
	require.True(t, ok)
	assert.Equal(t, "builtin", spec.ProviderType)
}
