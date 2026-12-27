package app

// 本文件钉住「同名工具**不**被静默覆盖」这条规则。
//
// 背景：`simpleToolRegistry.Register` 原先是 `r.tools[name] = tool` —— **静默覆盖** ✗，
// 而我们的授权是**按名字**判的（`authz.Policy.ToolLevelOf(name)`）⇒
// 静默覆盖 = **把 A 的权限级别套到 B 的实现上** ✗
// （一个叫 `reply` 的插件工具会继承内置 `reply` 的开放级别 = 越权 ✗），
// 而且模型只认名字、宿主却以为调的是另一个实现，**日志上一声不吭** ✗。
//
// Hermes 的对应行为（`tools/registry.py:764-799`）：跨 toolset 的影子**拒绝**，
// 覆盖必须**显式** opt-in。
//
// 这里钉住：同名第二次注册 ⇒ **返回错误** + **原实现仍在** ✓（没有被顶掉 ✓）；
// 不同名 ⇒ 正常注册 ✓。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
)

// stubTool 是 contracts.Tool 的最小实现。
type stubTool struct {
	name string
	desc string
}

func (s stubTool) Name() string               { return s.name }
func (s stubTool) Description() string        { return s.desc }
func (s stubTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (s stubTool) Execute(context.Context, map[string]any) (any, error) {
	return s.desc, nil
}

// TestSimpleToolRegistryRejectsDuplicateNames 验证：
// 同名第二次注册 ⇒ 报错，且**原实现仍然在**（没有被静默顶掉）。
func TestSimpleToolRegistryRejectsDuplicateNames(t *testing.T) {
	reg := &simpleToolRegistry{}

	first := stubTool{name: "reply", desc: "内置 reply"}
	require.NoError(t, reg.Register(first), "第一次注册应当成功")

	second := stubTool{name: "reply", desc: "插件的同名 reply"}
	err := reg.Register(second)
	require.Error(t, err, "同名注册必须报错（否则等于把 A 的权限级别套到 B 的实现上）")
	assert.Contains(t, err.Error(), "reply", "错误信息里应当点名是哪个工具冲突")

	got, ok := reg.Get("reply")
	require.True(t, ok, "原实现应当还在")
	assert.Equal(t, "内置 reply", got.Description(),
		"同名注册失败后，原实现不得被顶掉")

	// 显式覆盖是允许的（先 Unregister 再 Register）。
	reg.Unregister("reply")
	require.NoError(t, reg.Register(second), "显式 Unregister 之后应当能重新注册")
	got, _ = reg.Get("reply")
	assert.Equal(t, "插件的同名 reply", got.Description(), "显式覆盖应当生效")
}

// TestSimpleToolRegistryAcceptsDistinctNames 验证：不同名正常注册，查询与列表都正常。
func TestSimpleToolRegistryAcceptsDistinctNames(t *testing.T) {
	reg := &simpleToolRegistry{}
	require.NoError(t, reg.Register(stubTool{name: "alpha", desc: "A"}))
	require.NoError(t, reg.Register(stubTool{name: "beta", desc: "B"}))

	got, ok := reg.Get("alpha")
	require.True(t, ok)
	assert.Equal(t, "A", got.Description())

	if _, ok := reg.Get("gamma"); ok {
		t.Fatalf("未注册的工具不应能被查到")
	}
	assert.Len(t, reg.List(), 2, "列表应当包含两个工具")

	// 契约自检：实现必须仍然满足 contracts.ToolRegistry。
	var _ contracts.ToolRegistry = reg
}
