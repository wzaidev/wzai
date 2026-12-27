package htmlrender

// HTML 渲染接口定义的单元测试（htmlrender.go）。
//
// 关键回归点：NoopRenderer.Render 以前返回 (nil, nil) ——
// 既没有结果也没有错误，与它自己的注释（「返回未实现错误」）矛盾。
// 调用方只判断 err != nil 的话，就会拿到一个 nil 的 *RenderResult 并解引用它 → panic。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNoopRendererReturnsError 验证空实现返回明确错误而不是 (nil, nil)。
func TestNoopRendererReturnsError(t *testing.T) {
	var r Renderer = &NoopRenderer{}
	result, err := r.Render(context.Background(), &RenderRequest{HTML: "<b>hi</b>"})
	require.Error(t, err, "空实现必须返回错误，不能返回 (nil, nil)")
	assert.ErrorIs(t, err, ErrNotConfigured)
	assert.Nil(t, result, "出错时不应返回结果")
}

// TestNoopRendererNotAvailable 验证空实现报告不可用。
func TestNoopRendererNotAvailable(t *testing.T) {
	var r Renderer = &NoopRenderer{}
	assert.False(t, r.Available(context.Background()))
}

// TestNoopRendererNilReceiver 验证 nil 接收者也不会 panic。
func TestNoopRendererNilReceiver(t *testing.T) {
	var n *NoopRenderer
	result, err := n.Render(context.Background(), &RenderRequest{})
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.False(t, n.Available(context.Background()))
}
