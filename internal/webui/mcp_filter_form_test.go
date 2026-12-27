package webui

// MCP「工具过滤（include / exclude）」表单的前端测试。
//
// 关注点两条：
//  1. 表单**真的把 include / exclude 两个列表提交出去** ✓ —— 而且提交的
//     **请求形状**必须后端吃得住（否则页面看着能填、实际存不进去 ✗）;
//  2. 口径说明（白名单 / 黑名单 / 通配 / 空串 / 生效时机）**看得见** ✓ ——
//     这是用户唯一能学到语义的地方，少一句就只能靠猜 ✗。
//
// ⚠️ 断言一律**收窄到具体函数或常量**（jsFunction / jsConst）✓ ——
// 注释里写着同一句话**不算数** ✗（这坑我踩过一次了）。

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// TestMCPFilterFormSavesIncludeAndExclude 验证：表单真的提交 include/exclude
// 两个列表，且这份请求**后端吃得住**（配置里真的被改到了 ✓）。
func TestMCPFilterFormSavesIncludeAndExclude(t *testing.T) {
	html := readStatic(t, "index.html")
	js := readStatic(t, "app.js")

	// ① 表单元素齐全 ✓。
	assertHas(t, html, `id="mcp-filter-server"`, "必须有服务器选择框")
	assertHas(t, html, `id="mcp-filter-include"`, "必须有 include 输入框")
	assertHas(t, html, `id="mcp-filter-exclude"`, "必须有 exclude 输入框")
	assertHas(t, html, `id="mcp-filter-save"`, "必须有保存按钮")

	// ② 保存函数**提交了两个列表** ✓。
	save := jsFunction(t, js, "saveMCPFilter")
	assertHas(t, save, "tool_filter.include", "提交里必须带 include 列表")
	assertHas(t, save, "tool_filter.exclude", "提交里必须带 exclude 列表")
	assertHas(t, save, "mcp.servers[", "提交必须定位到具体服务器（点号路径）")
	// 走**既有**的配置写入接口，不另造一套 ✓。
	assertHas(t, save, "'/api/config'", "必须复用既有的 /api/config 写入接口")
	assertHas(t, save, "patches", "必须用既有的 patches 提交形式")
	// 两个列表都是**数组**（不是逗号串）✓ ⇒ 后端能直接落成 []string。
	assertHas(t, save, "parsePatternList(el('mcp-filter-include').value)",
		"include 必须由 parsePatternList 拆成数组")
	assertHas(t, save, "parsePatternList(el('mcp-filter-exclude').value)",
		"exclude 必须由 parsePatternList 拆成数组")

	// ③ 空项被丢掉 ⇒ 空串等于没配（既有实现的语义 ✓），
	//    不能因为多敲一个逗号就把工具全排掉 ✗。
	parse := jsFunction(t, js, "parsePatternList")
	assertHas(t, parse, "filter", "必须过滤掉空项（空串等于没配）")
	assertHas(t, parse, "s !== ''", "空串必须被丢掉")

	// ④ ⚠️ 后端**吃得住前端发出的这份请求**（形状必须对得上）——
	//    否则页面看着能填、实际存不进去 ✗。
	h := newHarness(t)
	cfg := h.cfgMgr.Config()
	cfg.MCP.Servers = []config.MCPServerItemConfig{
		{Name: "srv-a", Transport: "stdio"},
	}
	require.NoError(t, h.cfgMgr.Save(cfg))

	body := map[string]any{
		"patches": map[string]any{
			"mcp.servers[0].tool_filter.include": []string{"search_*"},
			"mcp.servers[0].tool_filter.exclude": []string{"search_files"},
		},
	}
	w := doReq(h.router, h.authReq(http.MethodPatch, "/api/config", body))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	saved := h.cfgMgr.Config().MCP.Servers[0].ToolFilter
	assert.Equal(t, []string{"search_*"}, saved.Include, "白名单必须真的写进配置")
	assert.Equal(t, []string{"search_files"}, saved.Exclude, "黑名单必须真的写进配置")
}

// TestMCPFilterFormExplainsTheSemantics 验证：页面上**看得见**白名单 /
// 黑名单 / 通配 / 空串的口径说明。
func TestMCPFilterFormExplainsTheSemantics(t *testing.T) {
	html := readStatic(t, "index.html")
	js := readStatic(t, "app.js")

	// ① 页面有专属的口径说明位置 ✓。
	assertHas(t, html, `id="mcp-filter-help"`, "必须有显示口径说明的元素")

	// ② 口径说明**真的被填进去**（不是只留了个空壳元素）✓。
	bind := jsFunction(t, js, "bindEvents")
	assertHas(t, bind, "el('mcp-filter-help').textContent = MCP_FILTER_HELP",
		"口径说明必须被写进页面")

	// ③ ⚠️ 断言**限定在常量声明里** ⇒ 注释里写着同一句话不算数 ✓。
	help := jsConst(t, js, "MCP_FILTER_HELP")
	assertHas(t, help, "白名单", "必须讲清 include 是白名单")
	assertHas(t, help, "黑名单", "必须讲清 exclude 是黑名单")
	assertHas(t, help, "只有命中的工具放行", "必须讲清白名单非空时只有命中的放行")
	assertHas(t, help, "白名单里的也能被排除掉", "必须讲清黑名单能压过白名单")
	assertHas(t, help, "通配", "必须讲清支持通配")
	assertHas(t, help, "空串等于没配", "必须讲清空串等于没配")
	assertHas(t, help, "会话级快照", "必须讲清生效时机（会话级快照 ⇒ 新会话或重启）")
}
