package webui

// 工具权限级别可视化编辑器（WebUI 配置页）的回归测试。
//
// 背景：registry.md §五 记录的「可视化权限编辑器未做」—— 之前只能手改
// bot_config.toml 或靠通用 JSON 配置框。现在配置页提供 security.tool_levels
// 的可视化表格，并复用既有的 PATCH /api/config 写入路径。
//
// 两条用例：
//   1. 前端真的提交 security.tool_levels 整张 map，且后端确实能吃住并落进配置；
//   2. 口径说明必须显示在页面上（模型看到的可达名 ≠ 登记的权限键；删除行即回退默认）。

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToolLevelsEditorSavesThroughConfigPatch 验证前端表单存在、走既有配置接口、
// 且后端能把整张 tool_levels map 写入并校验。
func TestToolLevelsEditorSavesThroughConfigPatch(t *testing.T) {
	html := readStatic(t, "index.html")
	js := readStatic(t, "app.js")

	// ① 页面元素齐全。
	assertHas(t, html, `id="tool-levels-table"`, "必须有工具权限级别表格")
	assertHas(t, html, `id="tool-level-add-key"`, "必须有新增权限键输入框")
	assertHas(t, html, `id="tool-level-add-level"`, "必须有新增级别选择框")
	assertHas(t, html, `id="tool-levels-save"`, "必须有保存按钮")
	assertHas(t, html, `id="tool-levels-reload"`, "必须有重新读取按钮")
	assertHas(t, html, `id="tool-levels-help"`, "必须有口径说明元素")

	// ② 读取/保存函数真的走既有配置接口。
	load := jsFunction(t, js, "loadToolLevels")
	assertHas(t, load, "/api/config?section=security", "读取必须来自既有配置接口的 security 段")
	assertHas(t, load, "tool_levels", "必须读取 tool_levels 字段")
	save := jsFunction(t, js, "saveToolLevels")
	assertHas(t, save, "'/api/config'", "保存必须复用既有 /api/config 接口")
	assertHas(t, save, "security.tool_levels", "保存必须定位到 security.tool_levels")
	assertHas(t, save, "value: toolLevels", "必须提交整张权限级别 map（删行即整体覆盖）")
	assertHas(t, save, "'PATCH'", "必须用 PATCH 方法")

	add := jsFunction(t, js, "addToolLevel")
	assertHas(t, add, "tool-level-add-key", "新增必须读取输入的权限键")
	assertHas(t, add, "tool-level-add-level", "新增必须读取选择的级别")
	render := jsFunction(t, js, "renderToolLevels")
	assertHas(t, render, "data-level-key", "每行必须能切换级别")
	assertHas(t, render, "data-level-remove", "每行必须能移除覆盖项")

	// ③ 后端集成：前端发出的同形请求必须真的写进配置并通过校验。
	h := newHarness(t)
	body := map[string]any{
		"path": "security.tool_levels",
		"value": map[string]any{
			"run_command":     "admin",
			"note_add":        "operator",
			"server_a__reply": "open",
		},
	}
	w := doReq(h.router, h.authReq(http.MethodPatch, "/api/config", body))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	saved := h.cfgMgr.Config().Security.ToolLevels
	assert.Equal(t, "admin", saved["run_command"])
	assert.Equal(t, "operator", saved["note_add"])
	assert.Equal(t, "open", saved["server_a__reply"])

	// 整体覆盖：删除某键 = 提交一个不再包含它的 map。
	w = doReq(h.router, h.authReq(http.MethodPatch, "/api/config", map[string]any{
		"path":  "security.tool_levels",
		"value": map[string]any{"run_command": "admin"},
	}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	after := h.cfgMgr.Config().Security.ToolLevels
	_, stillThere := after["note_add"]
	assert.False(t, stillThere, "整张 map 覆盖后移除的键必须真的消失（回退默认级别）")
	assert.Equal(t, "admin", after["run_command"])
}

// TestToolLevelsEditorExplainsKeySemantics 验证口径说明真的显示在页面上：
// 必须讲清「模型看到的是可达名，登记用的是权限键」以及级别取值。
func TestToolLevelsEditorExplainsKeySemantics(t *testing.T) {
	html := readStatic(t, "index.html")
	js := readStatic(t, "app.js")

	assertHas(t, html, `id="tool-levels-help"`, "必须有显示口径说明的元素")
	bind := jsFunction(t, js, "bindEvents")
	assertHas(t, bind, "el('tool-levels-help').textContent = TOOL_LEVELS_HELP",
		"口径说明必须被写进页面")
	assertHas(t, bind, "el('tool-level-add').addEventListener('click', addToolLevel)",
		"添加按钮必须接线")
	assertHas(t, bind, "el('tool-levels-save').addEventListener('click', saveToolLevels)",
		"保存按钮必须接线")

	help := jsConst(t, js, "TOOL_LEVELS_HELP")
	assertHas(t, help, "security.tool_levels", "必须说明编辑的是哪个配置段")
	assertHas(t, help, "权限键", "必须说明键是权限判定键")
	assertHas(t, help, "<server>__<tool>", "必须给出 MCP 完整权限键格式")
	assertHas(t, help, "可达名", "必须提醒模型看到的是可达名")
	assertHas(t, help, "不会生效", "必须讲清照可达名登记不会生效")
	assertHas(t, help, "open / operator / admin", "必须列出合法级别")
	assertHas(t, help, "回退", "必须说明删除覆盖项后回退默认级别")
	assertHas(t, help, "热重载", "必须说明保存后热重载生效")

	// 表格里的级别选项必须覆盖三个合法值。
	levels := jsConst(t, js, "TOOL_LEVEL_VALUES")
	assertHas(t, levels, "'open'", "必须包含 open")
	assertHas(t, levels, "'operator'", "必须包含 operator")
	assertHas(t, levels, "'admin'", "必须包含 admin")
}
