package maisaka

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/maisaka/tools"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

func weatherPluginSource(t *testing.T, count int) *pluginruntime.ToolProviderSource {
	t.Helper()
	fixtures := make([]pluginToolFixture, count)
	for i := range fixtures {
		name := fmt.Sprintf("weather_%02d", i)
		fixtures[i] = pluginToolFixture{
			name:        name,
			description: strings.Repeat("weather query tool for "+name+" ", 35),
			params:      map[string]any{"type": "object", "properties": map[string]any{}},
			result:      map[string]any{"source": name},
		}
	}
	source, _ := newPluginToolSource(t, fixtures)
	return source
}

func activatePluginSource(t *testing.T, source *pluginruntime.ToolProviderSource) {
	t.Helper()
	t.Cleanup(func() { pluginruntime.SetActiveToolProviderResolver(nil) })
	pluginruntime.SetActiveToolProviderResolver(func() *pluginruntime.ToolProviderSource { return source })
}

func matchedTools(result tools.Result) []string {
	raw, _ := result.Metadata["matched_tool_names"].([]string)
	return raw
}

func runToolSearch(t *testing.T, rt *Runtime, args map[string]any) tools.Result {
	t.Helper()
	handler := rt.builtinHandler("tool_search")
	require.NotNil(t, handler)
	return handler(tools.Invocation{Arguments: args})
}

// TestToolSearchLimitOptions 验证 default/max 两个检索配额真的生效。
func TestToolSearchLimitOptions(t *testing.T) {
	source := weatherPluginSource(t, 8)
	activatePluginSource(t, source)

	rt := NewRuntime(RuntimeOptions{SessionID: "session-search-default"})
	_ = rt.allToolOptions()
	out := runToolSearch(t, rt, map[string]any{"query": "weather"})
	assert.Len(t, matchedTools(out), 5, "未传 limit 应使用 search_default_limit=5")

	rt = NewRuntime(RuntimeOptions{
		SessionID: "session-search-max",
		ToolSearch: &tools.ToolSearchOptions{
			Enabled: true, SearchDefaultLimit: 2, MaxSearchLimit: 3, Listing: "off", ListingMaxTokens: 4000,
		},
	})
	_ = rt.allToolOptions()
	out = runToolSearch(t, rt, map[string]any{"query": "weather"})
	assert.Len(t, matchedTools(out), 2, "未传 limit 应使用 search_default_limit=2")
	out = runToolSearch(t, rt, map[string]any{"query": "weather", "limit": 100})
	assert.Len(t, matchedTools(out), 3, "模型请求不得超过 max_search_limit")
}

// TestToolSearchDisabledHidesWholeDeferredFace 验证 enabled=off 时桥梁和检索都不可达。
func TestToolSearchDisabledHidesWholeDeferredFace(t *testing.T) {
	source := weatherPluginSource(t, 1)
	activatePluginSource(t, source)
	rt := NewRuntime(RuntimeOptions{
		SessionID:  "session-search-off",
		ToolSearch: &tools.ToolSearchOptions{Enabled: false, Listing: "off", ListingMaxTokens: 4000},
	})
	surface := pluginToolNames(rt.allToolOptions())
	assert.False(t, surface["tool_search"])
	assert.False(t, surface["tool_call"])

	handler := rt.builtinHandler("tool_search")
	require.NotNil(t, handler)
	out := handler(tools.Invocation{Arguments: map[string]any{"query": "weather"}})
	assert.Contains(t, out.ErrorMessage, "deferred tools 注册表尚未初始化")
}

// TestToolSearchListingThresholdPct 验证嵌入预算受 context_length × threshold_pct 限制。
func TestToolSearchListingThresholdPct(t *testing.T) {
	source, _ := newPluginToolSource(t, []pluginToolFixture{{
		name:        "long_weather",
		description: strings.Repeat("weather ", 1000),
		params:      map[string]any{"type": "object", "properties": map[string]any{}},
		result:      map[string]any{"source": "weather"},
	}})
	activatePluginSource(t, source)

	// 200K × 5% = 10K tokens，仍超过 listing_max_tokens=4000，但单工具 full 明显超限
	// ⇒ 应先降级到名字清单，而不是把 1000 行描述塞进 prompt。
	rt := NewRuntime(RuntimeOptions{
		SessionID:     "session-listing-threshold-full",
		ContextLength: 200000,
		ToolSearch: &tools.ToolSearchOptions{
			Enabled: true, Listing: "on", ListingMaxTokens: 4000, ThresholdPct: 5,
		},
	})
	full := rt.toolsPromptBlock()
	assert.Contains(t, full, "long_weather")
	assert.False(t, strings.Contains(full, strings.Repeat("weather ", 50)),
		"预算不足时不得把超长说明嵌入 prompt")

	// 100 × 5% = 5 tokens，低于名字清单 ⇒ 只保留数量提示。
	rt = NewRuntime(RuntimeOptions{
		SessionID:     "session-listing-threshold-hint",
		ContextLength: 100,
		ToolSearch: &tools.ToolSearchOptions{
			Enabled: true, Listing: "on", ListingMaxTokens: 4000, ThresholdPct: 5,
		},
	})
	hint := rt.toolsPromptBlock()
	assert.NotContains(t, hint, "long_weather", "极低百分比不得泄露目录名字")
	assert.Contains(t, hint, "共 2 个 deferred 工具")

	// 未知 context_length 使用 10K × 100% = 10K tokens，再被 max 夹到 4000；
	// 单工具名字行可以列出，超长说明仍不嵌入。
	rt = NewRuntime(RuntimeOptions{
		SessionID: "session-listing-threshold-unknown",
		ToolSearch: &tools.ToolSearchOptions{
			Enabled: true, Listing: "on", ListingMaxTokens: 4000, ThresholdPct: 100,
		},
	})
	unknown := rt.toolsPromptBlock()
	assert.Contains(t, unknown, "long_weather")
	assert.False(t, strings.Contains(unknown, strings.Repeat("weather ", 50)))
}

// TestToolSearchListingBudgetForms 验证嵌入目录 auto 降级和 off 的边界。
func TestToolSearchListingBudgetForms(t *testing.T) {
	source := weatherPluginSource(t, 8)
	activatePluginSource(t, source)

	rt := NewRuntime(RuntimeOptions{
		SessionID:  "session-listing-off",
		ToolSearch: &tools.ToolSearchOptions{Enabled: true, Listing: "off", ListingMaxTokens: 4000},
	})
	assert.NotContains(t, rt.toolsPromptBlock(), "deferred 工具目录", "listing=off 不嵌入目录")

	// listing=off 与短目录分开验证：2 个工具加 view_forward 的完整块能放进 4K 预算。
	smallSource := weatherPluginSource(t, 2)
	activatePluginSource(t, smallSource)
	rt = NewRuntime(RuntimeOptions{
		SessionID:     "session-listing-full",
		ContextLength: 200000,
		ToolSearch: &tools.ToolSearchOptions{
			Enabled: true, Listing: "on", ListingMaxTokens: 4000, ThresholdPct: 5,
		},
	})
	full := rt.toolsPromptBlock()
	assert.Contains(t, full, "deferred 工具目录")
	assert.Contains(t, full, "weather_00")
	assert.Contains(t, full, "参数：", "预算充足时保留参数摘要")

	// 100 个超长说明 > 4K 预算；未知 context_length 的 10K×5% 同样不足以嵌入 full。
	// 200 token 上限足够名字清单，不足以参数摘要。
	longSource := weatherPluginSource(t, 100)
	activatePluginSource(t, longSource)
	rt = NewRuntime(RuntimeOptions{
		SessionID:     "session-listing-names",
		ContextLength: 100000,
		ToolSearch:    &tools.ToolSearchOptions{Enabled: true, Listing: "on", ListingMaxTokens: 500, ThresholdPct: 5},
	})
	names := rt.toolsPromptBlock()
	require.Contains(t, names, "deferred 工具目录")
	assert.Contains(t, names, "weather_00")
	assert.False(t, strings.Contains(names, "参数："), "低预算应降级为名字清单")
}
