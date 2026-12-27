package webui

// 投递记录页面的前端测试。
//
// 为什么测静态资源：控制台前端是**原生 JS、无构建步骤**（static/index.html +
// static/app.js + static/style.css），Go 侧没有 JS 引擎 ⇒
// 页面行为只能靠"断言静态资源里确实有这些逻辑"来钉（与既有
// TestStaticIndex / TestStaticAppJS 同一口径 ✓）。
//
// 关注点两条：
//  1. 页面**真的会去请求**投递账本接口，并把条目（目标、结果类别）
//     **渲染出来** ✓ —— 否则页面就是个空壳 ✓；
//  2. 口径说明（note）**必须显示在页面上** ✓ —— 这是防误读的护栏：
//     kind=sent 只代表"交给了平台"，不代表"用户看到了"✗✗。

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readStatic 读内嵌的静态资源（真实文件，不是测试桩 ✓）。
func readStatic(t *testing.T, name string) string {
	t.Helper()
	data, err := embeddedStatic.ReadFile("static/" + name)
	require.NoError(t, err, "读不到静态资源 %s", name)
	return string(data)
}

// jsFunction 截取 app.js 里某个函数的源码（用于把断言**限定在该函数内** ✓）。
func jsFunction(t *testing.T, src, name string) string {
	t.Helper()
	start := strings.Index(src, "function "+name+"(")
	require.GreaterOrEqual(t, start, 0, "app.js 里找不到函数 %s", name)
	rest := src[start:]
	end := strings.Index(rest, "\n  function ")
	if end < 0 {
		return rest
	}
	return rest[:end]
}

// jsConst 取 app.js 里某个字符串常量的声明（含字面量）。
//
// ⚠️ 必须**限定在常量声明里**再断言文案：否则注释里出现同一句话
// 就会让断言"通过"，而真正显示给用户的那份文案已经被改掉了 ✗。
func jsConst(t *testing.T, src, name string) string {
	t.Helper()
	start := strings.Index(src, "const "+name+" =")
	require.GreaterOrEqual(t, start, 0, "app.js 里找不到常量 %s", name)
	rest := src[start:]
	end := strings.Index(rest, ";\n")
	require.Greater(t, end, 0, "常量 %s 的声明没有正常结束", name)
	return rest[:end]
}

// assertHas 断言源码里含有某段内容。
//
// 不用 assert.Contains：它失败时会把**整段源码**打进错误输出（几百行），
// 真正的失败点被淹没 ⇒ 这里只报"缺了哪一段" ✓。
func assertHas(t *testing.T, src, want, msg string) {
	t.Helper()
	assert.True(t, strings.Contains(src, want), "%s（缺：%s）", msg, want)
}

// TestDeliveryPageFetchesAndRendersTheLedger 验证：页面会请求
// /api/delivery/ambiguous，并把条目（目标与结果类别）渲染出来。
func TestDeliveryPageFetchesAndRendersTheLedger(t *testing.T) {
	html := readStatic(t, "index.html")
	js := readStatic(t, "app.js")

	// ① 页面注册了（Tab + 面板 + 表格）✓。
	assertHas(t, html, `data-tab="delivery"`, "必须注册投递记录页签")
	assertHas(t, html, `id="panel-delivery"`, "必须有投递记录面板")
	assertHas(t, html, `id="delivery-table"`, "必须有投递记录表格")
	assertHas(t, html, `id="delivery-detail-table"`, "必须有投递明细表格（按标识查全部尝试）")

	// ② 页面**真的会请求**投递账本接口 ✓。
	load := jsFunction(t, js, "loadDelivery")
	assertHas(t, load, "/api/delivery/ambiguous",
		"页面必须请求 /api/delivery/ambiguous（结果不确定的那一屏）")

	// ③ 条目被**渲染出来** ✓：目标与结果类别都要进表格。
	assertHas(t, load, "entries.map", "必须把接口返回的条目渲染成表格行")
	assertHas(t, load, "esc(e.target)", "渲染必须带上投递目标")
	assertHas(t, load, "e.kind", "渲染必须带上结果类别（kind）")
	assertHas(t, load, "e.attempt", "渲染必须带上尝试次数")
	assertHas(t, load, "e.reason", "渲染必须带上原因")
	assertHas(t, load, "e.at", "渲染必须带上时间")

	// 按标识查明细的那条路径也在 ✓。
	lookup := jsFunction(t, js, "lookupDelivery")
	assertHas(t, lookup, "/api/delivery/", "明细必须走 /api/delivery/:id")
	assertHas(t, lookup, "e.message_id", "明细必须渲染平台消息 ID")
}

// TestDeliveryPageShowsTheScopeNote 验证：口径说明（note）**显示在页面上**
// —— 防误读的护栏：kind=sent 不代表用户已看到。
func TestDeliveryPageShowsTheScopeNote(t *testing.T) {
	html := readStatic(t, "index.html")
	js := readStatic(t, "app.js")

	// ① 页面里有一个**专属的口径说明位置** ✓。
	assertHas(t, html, `id="delivery-note"`, "必须有显示口径说明的元素")

	// ② 它在投递面板里，且**排在表格之前** ⇒ 一进页面就看得见，
	//    不是藏在页尾的脚注 ✓。
	panelStart := strings.Index(html, `id="panel-delivery"`)
	notePos := strings.Index(html, `id="delivery-note"`)
	tablePos := strings.Index(html, `id="delivery-table"`)
	require.GreaterOrEqual(t, panelStart, 0)
	require.GreaterOrEqual(t, notePos, 0)
	require.Greater(t, notePos, panelStart, "口径说明必须在投递面板内")
	require.Less(t, notePos, tablePos, "口径说明必须排在条目表格**之前**（不能藏起来）")

	// ③ 页面把后端给的 note **原样显示** ✓（后端口径是权威的）。
	load := jsFunction(t, js, "loadDelivery")
	assertHas(t, load, "el('delivery-note').textContent", "页面必须把 note 写进口径说明元素")
	assertHas(t, load, "d.note", "必须显示后端返回的 note")

	// ④ ⚠️ 兜底文案：即使后端的 note 拿不到，页面**也必须**把这条口径摆在明面上 ——
	//    否则用户会把 kind=sent 误读成「用户看到了」✗✗。
	//
	// ⚠️ 断言**限定在常量声明里** ⇒ 注释里写着同一句话不算数 ✓
	//    （真正显示给用户的是那个字面量 ✓）。
	fallback := jsConst(t, js, "DELIVERY_NOTE_FALLBACK")
	assertHas(t, fallback, "不代表用户已看到", "兜底文案必须点明 sent 不代表用户已看到")
	assertHas(t, fallback, "failed_ambiguous", "兜底文案必须点明不确定的结果禁止自动重发")

	// 兜底文案真的被用上了（拿不到后端 note 时显示它）✓。
	assertHas(t, load, "DELIVERY_NOTE_FALLBACK", "拿不到后端 note 时必须回落到兜底文案")

	// ⑤ 后端的口径本身也要含这句（前后端一致 ✓）。
	assert.Contains(t, deliveryNote, "不代表用户已看到",
		"后端 note 必须点明 sent 只代表交给了平台")
}
