package webui

// MCP「工具清单与权限键」的前端测试。
//
// 为什么这一列必须显眼：模型看到的是**工具名**（可能是裸名），
// 而权限登记用的是**权限键**（完整名 server__tool）⇒
// 运维照着工具名登记 ⇒ 登记了却不生效 ✗ ⇒ 权限键必须显眼 + 可复制 ✓。
//
// ⚠️ 断言一律**收窄到具体函数或常量**（jsFunction / jsConst）✓ ——
// 注释里写着同一句话**不算数** ✗。
//
// ⚠️ 前端是原生 JS、Go 侧**没有 JS 引擎** ⇒ 这里断言的是
// "静态资源里确实有这些逻辑"（与既有前端测试同一口径 ✓）。

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/mcp"
)

// fakeMCPStatus 是只返回固定状态快照的 MCP 服务替身。
type fakeMCPStatus struct {
	status mcp.Status
}

func (f *fakeMCPStatus) GetStatusSnapshot() mcp.Status { return f.status }

func (f *fakeMCPStatus) Reload(context.Context, config.MCPConfig, *mcp.HostCallbacks) error {
	return nil
}

// TestMCPFilterFormShowsTheAuthzKeyColumn 验证：MCP 卡片里**确实有**工具清单表，
// 权限键这一列**显眼 + 可复制**，并且口径那句话**写在常量里**（不是注释里）。
func TestMCPFilterFormShowsTheAuthzKeyColumn(t *testing.T) {
	html := readStatic(t, "index.html")
	js := readStatic(t, "app.js")

	// ① 工具清单表就放在**过滤表单这张卡里**（不许新开一张卡 ✓）。
	filterIdx := strings.Index(html, `id="mcp-filter-save"`)
	toolIdx := strings.Index(html, `id="mcp-tool-table"`)
	require.GreaterOrEqual(t, filterIdx, 0, "必须有过滤表单")
	require.GreaterOrEqual(t, toolIdx, 0, "必须有工具清单表")
	assert.Greater(t, toolIdx, filterIdx, "工具清单表必须放在过滤表单之后")
	nextCard := strings.Index(html[filterIdx:], `<div class="card">`)
	require.Greater(t, nextCard, 0, "过滤表单之后应当还有下一张卡")
	assert.Less(t, toolIdx-filterIdx, nextCard,
		"工具清单表必须与过滤表单在**同一张卡**里（不许新开一张卡）")

	// ② 三列齐全：服务器 / 工具名 / **权限键** ✓。
	assertHas(t, html, "<th>服务器</th>", "必须有服务器列")
	assertHas(t, html, "<th>工具名</th>", "必须有工具名列")
	assertHas(t, html, "<th>权限键</th>", "必须有权限键列")
	assertHas(t, html, `id="mcp-tool-authz-help"`, "必须有口径说明的位置")

	// ③ 渲染函数**真的读了权限键**，并且权限键**可复制** ✓。
	render := jsFunction(t, js, "renderMCPToolTable")
	assertHas(t, render, "tool.server", "必须渲染服务器名")
	assertHas(t, render, "tool.name", "必须渲染模型看到的工具名")
	assertHas(t, render, "tool.authz_key", "必须渲染权限键")
	assertHas(t, render, "data-copy-authz", "权限键必须可一键复制")
	assertHas(t, render, "copyText", "复制动作必须真的走剪贴板")

	// ④ 状态加载时**调用**了渲染函数 ✓（函数存在但没人调 = 页面是空的 ✗）。
	load := jsFunction(t, js, "loadMCP")
	assertHas(t, load, "renderMCPToolTable", "加载 MCP 状态时必须渲染工具清单")

	// ⑤ 口径说明**真的被写进页面** ✓。
	bind := jsFunction(t, js, "bindEvents")
	assertHas(t, bind, "el('mcp-tool-authz-help').textContent = MCP_AUTHZ_KEY_HELP",
		"口径说明必须被写进页面")

	// ⑥ ⚠️ 断言**限定在常量声明里** ⇒ 注释里写着同一句话不算数 ✓。
	help := jsConst(t, js, "MCP_AUTHZ_KEY_HELP")
	assertHas(t, help, "模型看到的是『工具名』", "必须讲清模型看到的是工具名")
	assertHas(t, help, "登记用的是『权限键』", "必须讲清登记用的是权限键")
	assertHas(t, help, "两者不同是故意的", "必须讲清两者不同是故意的")
	assertHas(t, help, "reply", "必须讲清不能继承内置同名工具的权限级别")
}

// TestMCPStatusAPIExposesToolAuthzKeys 验证：后端状态里**带权限键** ✓
// —— 前端能显示出来，是因为 /api/mcp 真的给了这一列 ✓。
func TestMCPStatusAPIExposesToolAuthzKeys(t *testing.T) {
	h := newHarness(t)
	h.api.deps.MCP = &fakeMCPStatus{status: mcp.Status{
		Initialized: true,
		ServerCount: 1,
		ToolCount:   2,
		Servers: []mcp.ServerStatus{
			{
				Name:      "server-a",
				Transport: "stdio",
				Connected: true,
				ToolCount: 2,
				Tools: []mcp.ToolStatusEntry{
					{Server: "server-a", Name: "search", ToolName: "search", AuthzKey: "server-a__search"},
					{Server: "server-a", Name: "reply", ToolName: "reply", AuthzKey: "server-a__reply"},
				},
			},
		},
	}}

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/mcp", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	resp := decodeJSON(t, w)

	status, ok := resp["status"].(map[string]any)
	require.True(t, ok, "status 段必须是对象")
	servers, ok := status["servers"].([]any)
	require.True(t, ok, "status.servers 必须是数组")
	require.Len(t, servers, 1)
	server, ok := servers[0].(map[string]any)
	require.True(t, ok)
	tools, ok := server["tools"].([]any)
	require.True(t, ok, "服务器状态里必须带工具清单")
	require.Len(t, tools, 2)

	byKey := map[string]map[string]any{}
	for _, item := range tools {
		entry, ok := item.(map[string]any)
		require.True(t, ok)
		key, _ := entry["authz_key"].(string)
		byKey[key] = entry
	}

	search, ok := byKey["server-a__search"]
	require.True(t, ok, "权限键必须是完整名 server-a__search，实际 %v", byKey)
	assert.Equal(t, "search", search["name"], "工具名必须是模型看到的那个（裸名）")

	reply, ok := byKey["server-a__reply"]
	require.True(t, ok, "与内置同名的工具也要按完整名登记（不能继承内置 reply 的级别）")
	assert.Equal(t, "reply", reply["name"], "同名工具的模型可见名仍是裸名")
}
