package maisaka

// 本文件钉住「插件工具的结果也要截断」。
//
// 背景：通用工具输出截断（§123 ✓）已经接在**内置**工具与 **MCP** 工具上 ✓，
// 但**插件**工具的结果走的是另一条分支 ✓ ⇒ **没有截断** ✗ ⇒
// 一个回 1 MB 内容的插件 ⇒ 一次调用就把上下文撑爆 ✗（插件是**宿主自己装的** ✓
// ⇒ 但它仍然可能回超大内容 ✓ —— 信任不等于有界 ✓）。
//
// ⚠️ 与 §123 同款的两条要求 ✓：
//  1. 截断后必须**明示**「已截断」✓ —— 否则模型会把截断当完整结果 ✗；
//  2. 标记要放在**结果开头** ✓ —— 下游的延迟结果合并层只取每条结果的前 400 字 ✓
//     ⇒ 标记放中间会被合并层切掉 ✗。

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// TestPluginToolOutputIsTruncated 验证：
// 插件回超大内容 ⇒ 结果被截断 ✓ 且**明示已截断** ✓。
func TestPluginToolOutputIsTruncated(t *testing.T) {
	big := strings.Repeat("x", 200000)
	source, _ := newPluginToolSource(t, []pluginToolFixture{{
		name:        "big",
		description: "回超大内容",
		params:      map[string]any{"type": "object", "properties": map[string]any{}},
		result:      map[string]any{"blob": big},
	}})
	defer pluginruntime.SetActiveToolProviderResolver(nil)
	pluginruntime.SetActiveToolProviderResolver(func() *pluginruntime.ToolProviderSource { return source })

	rt := NewRuntime(RuntimeOptions{SessionID: "session-plugin-limit"})
	out := rt.InvokeDeferredTool(context.Background(), "demo.big", nil)

	assert.Less(t, len(out), 100000, "插件结果必须被截断（否则一次调用就能撑爆上下文）")
	assert.Contains(t, out, "已截断", "截断必须明示，否则模型会把截断当完整结果")
}

// TestPluginTruncationNoticeIsAtTheStart 验证：
// 截断标记在**结果开头** ✓ —— 下游的延迟结果合并层只取每条结果的前 400 字 ✓
// ⇒ 标记放中间会被切掉 ⇒ 模型就看不到「已截断」了 ✗。
func TestPluginTruncationNoticeIsAtTheStart(t *testing.T) {
	big := strings.Repeat("y", 200000)
	source, _ := newPluginToolSource(t, []pluginToolFixture{{
		name:        "big",
		description: "回超大内容",
		params:      map[string]any{"type": "object", "properties": map[string]any{}},
		result:      map[string]any{"blob": big},
	}})
	defer pluginruntime.SetActiveToolProviderResolver(nil)
	pluginruntime.SetActiveToolProviderResolver(func() *pluginruntime.ToolProviderSource { return source })

	rt := NewRuntime(RuntimeOptions{SessionID: "session-plugin-limit"})
	out := rt.InvokeDeferredTool(context.Background(), "demo.big", nil)
	require.NotEmpty(t, out)

	head := out
	if len(head) > 400 {
		head = head[:400]
	}
	assert.Contains(t, head, "已截断",
		"截断标记必须在结果开头（前 400 字内），否则会被延迟结果的合并层切掉")
}
