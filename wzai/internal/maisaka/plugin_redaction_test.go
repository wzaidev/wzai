package maisaka

// 本文件钉住「插件工具的返回值进模型上下文前必须脱敏」。
//
// 背景：插件的返回值会**原样**回灌给模型 ✓（`formatPluginToolResult` ✓）⇒
// 插件回一个凭据 ⇒ 凭据就进了**模型上下文** ✗✗
// （对齐 Hermes「产出离开子进程前必须脱敏」✓ —— `tools/delegation_redaction.py` ✓）。
//
// ⚠️ 与 §160 的截断是**两件不同的事** ✓：
// 截断管「**多大**」✓，脱敏管「**里面有没有秘密**」✓ ⇒ **两个都要有** ✓ ✓。

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestPluginToolResultIsRedacted 验证：
// 插件返回值里的凭据在进上下文前被打码 ✓。
func TestPluginToolResultIsRedacted(t *testing.T) {
	out := formatPluginToolResult("demo.fetch", map[string]any{
		"url":    "https://api.example.com/v1?api_key=SECRET_VALUE",
		"result": "ok",
	})
	assert.NotContains(t, out, "SECRET_VALUE", "插件返回值里的凭据必须打码")
	assert.Contains(t, out, "REDACTED", "应当用统一占位符替换")
	assert.Contains(t, out, "api.example.com", "上下文要保留（排查需要）")
}

// TestSafePluginResultIsUnchanged 验证：
// 不含凭据的返回值**逐字不变** ✓ —— 脱敏不能误伤正常内容 ✓。
func TestSafePluginResultIsUnchanged(t *testing.T) {
	out := formatPluginToolResult("demo.weather", map[string]any{
		"city":        "北京",
		"temperature": 26,
	})
	assert.Contains(t, out, "北京")
	assert.Contains(t, out, "26")
	assert.NotContains(t, out, "REDACTED", "不含凭据的结果不该被改写")
}
