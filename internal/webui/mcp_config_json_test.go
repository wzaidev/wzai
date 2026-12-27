package webui

// MCP 配置 JSON 的**形状**护栏。
//
// ⚠️ 这条护栏经历过一次形态转换（**故意保留它的存在** ✓）：
// 曾经 `/api/mcp` 的 config 段只有 PascalCase（结构体没带 json tag ⇒ 用 Go 字段名）✓
// ⇒ 后来补了 json tag（snake_case）✓ ⇒ 曾加过一段"两套键都给"的兼容期 ✓
// ⇒ **兼容期已结束** ✓ ⇒ 现在只给 snake_case ✓。
//
// ⇒ 所以本文件现在断言的是**终态**：「只有 snake_case、没有 PascalCase」✓
// —— 它不是"兼容期存在的证明"，而是"**兼容期确实结束了**"的证明 ✓
// （删掉它，就没人能证明它结束了 ✗ ⇒ 所以**改写**而不是删除 ✓）。

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// assertNotHas 断言源码里**不含**某段内容。
func assertNotHas(t *testing.T, src, unwanted, msg string) {
	t.Helper()
	assert.False(t, strings.Contains(src, unwanted), "%s（不该出现：%s）", msg, unwanted)
}

// TestMCPConfigJSONIsSnakeCaseOnlyAfterCompatibilityPeriod 验证：
// /api/mcp 的 config 段**只有 snake_case**，兼容期的 PascalCase 老键已经收干净了。
func TestMCPConfigJSONIsSnakeCaseOnlyAfterCompatibilityPeriod(t *testing.T) {
	h := newHarness(t)
	cfg := h.cfgMgr.Config()
	cfg.MCP.Enable = true
	cfg.MCP.Servers = []config.MCPServerItemConfig{
		{
			Name:      "srv-a",
			Transport: "stdio",
			ToolFilter: config.MCPToolFilterConfig{
				Include: []string{"search_*"},
				Exclude: []string{"search_files"},
			},
		},
	}
	require.NoError(t, h.cfgMgr.Save(cfg))

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/mcp", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	resp := decodeJSON(t, w)
	view, ok := resp["config"].(map[string]any)
	require.True(t, ok, "config 段必须是对象")

	// ① 新键齐全 ✓。
	assert.Contains(t, view, "enable", "必须给 snake_case 的 enable")
	assert.Contains(t, view, "client", "必须给 snake_case 的 client")
	assert.Contains(t, view, "servers", "必须给 snake_case 的 servers")

	// ② ⚠️ 兼容期的老键（PascalCase）**必须已经收干净** ✓ ——
	//    留着就意味着"两套键并存"（响应体大一倍 + 两套键很丑 ✗）。
	assertNoKey(t, view, "Enable", "兼容期老键必须已经删掉")
	assertNoKey(t, view, "Client", "兼容期老键必须已经删掉")
	assertNoKey(t, view, "Servers", "兼容期老键必须已经删掉")

	// ③ server 层同理 ✓。
	newServers, ok := view["servers"].([]any)
	require.True(t, ok, "servers 必须是数组")
	require.Len(t, newServers, 1)
	newServer, ok := newServers[0].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, newServer, "name", "server 层必须给 snake_case 的 name")
	assert.Contains(t, newServer, "tool_filter", "server 层必须给 snake_case 的 tool_filter")
	assertNoKey(t, newServer, "Name", "server 层兼容期老键必须已经删掉")
	assertNoKey(t, newServer, "ToolFilter", "server 层兼容期老键必须已经删掉")

	// ④ tool_filter 层同理 ✓，且**值真的对得上**（不是空壳）✓。
	newFilter, ok := newServer["tool_filter"].(map[string]any)
	require.True(t, ok)
	assertNoKey(t, newFilter, "Include", "过滤层兼容期老键必须已经删掉")
	assertNoKey(t, newFilter, "Exclude", "过滤层兼容期老键必须已经删掉")
	newInclude, ok := newFilter["include"].([]any)
	require.True(t, ok)
	require.Len(t, newInclude, 1)
	assert.Equal(t, "search_*", newInclude[0], "新键的值必须是真的")
	newExclude, ok := newFilter["exclude"].([]any)
	require.True(t, ok)
	require.Len(t, newExclude, 1)
	assert.Equal(t, "search_files", newExclude[0], "新键的值必须是真的")
}

// assertNoKey 断言某个键**不存在**（兼容期老键是否收干净的判据 ✓）。
func assertNoKey(t *testing.T, m map[string]any, key, msg string) {
	t.Helper()
	_, exists := m[key]
	assert.False(t, exists, "%s（不该有键：%s）", msg, key)
}

// TestMCPFilterFormReadsTheSnakeCaseKeys 验证：前端**确实读 snake_case**，
// 且**不再**读 PascalCase ⇒ 兼容期结束后前端不用再改 ✓。
func TestMCPFilterFormReadsTheSnakeCaseKeys(t *testing.T) {
	js := readStatic(t, "app.js")

	// ① 读的是 snake_case ✓。
	load := jsFunction(t, js, "loadMCP")
	assertHas(t, load, "cfg.servers", "必须读 snake_case 的 servers")
	assertHas(t, load, "s.name", "必须读 snake_case 的 name")
	assertHas(t, load, "s.enabled", "必须读 snake_case 的 enabled")
	assertHas(t, load, "s.transport", "必须读 snake_case 的 transport")

	options := jsFunction(t, js, "loadMCPFilterOptions")
	assertHas(t, options, "s.name", "下拉框必须读 snake_case 的 name")

	fill := jsFunction(t, js, "fillMCPFilterForm")
	assertHas(t, fill, "server.tool_filter", "必须读 snake_case 的 tool_filter")
	assertHas(t, fill, "filter.include", "必须读 snake_case 的 include")
	assertHas(t, fill, "filter.exclude", "必须读 snake_case 的 exclude")

	// ② **不再**读 PascalCase ✓ ⇒ 兼容期结束后删掉老键，前端不用再动 ✓。
	//
	// ⚠️ 断言**限定在 MCP 相关的函数里** ⇒ 别的功能用到大写属性也不会误报 ✓。
	mcpParts := jsFunction(t, js, "loadMCP") +
		jsFunction(t, js, "loadMCPFilterOptions") +
		jsFunction(t, js, "fillMCPFilterForm") +
		jsFunction(t, js, "saveMCPFilter")
	assertNotHas(t, mcpParts, ".Servers", "不得再读 PascalCase 的 Servers")
	assertNotHas(t, mcpParts, ".ToolFilter", "不得再读 PascalCase 的 ToolFilter")
	assertNotHas(t, mcpParts, ".Include", "不得再读 PascalCase 的 Include")
	assertNotHas(t, mcpParts, ".Exclude", "不得再读 PascalCase 的 Exclude")
}
