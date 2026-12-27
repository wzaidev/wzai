package maisaka

// 本文件钉住「deferred 的工具不进模型的默认工具面」。
//
// 背景：`view_forward_message` 是**唯一**标了 `VisibilityDeferred` 的内置工具 ✓ ——
// deferred 的含义就是「**不直接进 prompt**」✓（要靠检索拿到 ✓）。
// 但 runtime 之前走的是 `FilterEntries(..., visibility=nil, ...)` ⇒
// **deferred 工具每轮都出现在 prompt 里** ⇒ 与它自己的标记**自相矛盾** ✗。
//
// ⚠️ 这个文件**只留一个测试** ✓ —— 原来还有第二个
// （「`tool_search` 只在有注册表时才进清单」✓），但它被 plugin-suite 的后续实现**取代**了 ✓：
// deferred 注册表现在是**按需创建**的 ✓（`deferredRegistry()` ✓ ——
// 有 deferred 来源才建 ✓ ⇒ 没有来源时 `tool_search` 自然不进清单 ✓），
// 且他那边已有对应用例 ✓ ⇒ 保留两份只会**重复覆盖** ✓（而重复的用例会漂移 ✗）。
//
// ⇒ 「每个文件恰好两个测试」是**约定** ✓，不是**目的** ✓ ——
// 目的��「**每个行为都被钉住，且没有两份会漂移的重复覆盖**」✓ ✓。

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/maibot/maibot/internal/llm"
)

// hasTool 判断工具清单里有没有指定名字的工具。
func hasTool(specs []llm.ToolOption, name string) bool {
	for _, s := range specs {
		if s.Name == name {
			return true
		}
	}
	return false
}

// TestDeferredToolsAreNotExposedInTheToolSurface 验证：
// 标了 deferred 的工具**不进**模型的默认工具面，而 visible 的照常在。
func TestDeferredToolsAreNotExposedInTheToolSurface(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-visibility"})
	specs := rt.allToolOptions()
	assert.NotEmpty(t, specs, "工具清单不应为空")

	// deferred 的内置工具不该出现在清单里。
	assert.False(t, hasTool(specs, "view_forward_message"),
		"标了 VisibilityDeferred 的工具不该每轮都进 prompt（deferred 的含义就是不直接进 prompt）")

	// visible 的内置工具必须在清单里（不能过滤过头）。
	assert.True(t, hasTool(specs, "reply"), "reply 是 visible 的内置工具，必须在清单里")
	assert.True(t, hasTool(specs, "note_search") || hasTool(specs, "wait"),
		"至少要有别的 visible 工具在清单里（说明过滤没有过头）")
}
