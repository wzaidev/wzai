// Package market 的错误模型单元测试。
//
// 市场业务包当前仅实现 errors.py 对应的 MarketError 部分
// （catalog/cache/sources/releases 尚未移植），测试覆盖错误类型与状态码约定。
package market

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMarketErrorCreation 验证错误构造器与状态码约定。
func TestMarketErrorCreation(t *testing.T) {
	// 通用构造。
	err := NewMarketError(404, "插件不存在")
	require.Equal(t, 404, err.StatusCode)
	require.Equal(t, "插件不存在", err.Error())

	// 便捷构造器与 Python 版数值一致。
	require.Equal(t, 404, ErrNotFound("x").StatusCode)
	require.Equal(t, 409, ErrConflict("x").StatusCode)
	require.Equal(t, 400, ErrBadRequest("x").StatusCode)
	require.Equal(t, 502, ErrBadGateway("x").StatusCode)
}

// TestIsMarketError 验证错误类型断言与包装判断。
func TestIsMarketError(t *testing.T) {
	err := NewMarketError(409, "匹配多个插件")
	marketErr, ok := IsMarketError(err)
	require.True(t, ok)
	require.Equal(t, 409, marketErr.StatusCode)

	// 非市场错误返回 false。
	_, ok = IsMarketError(errors.New("普通错误"))
	require.False(t, ok)
	_, ok = IsMarketError(nil)
	require.False(t, ok)

	// wrapMarket 保留状态码并格式化消息。
	wrapped := wrapMarket(502, "上游 %s 不可用", "market.example.com")
	require.Equal(t, 502, wrapped.StatusCode)
	require.Equal(t, "上游 market.example.com 不可用", wrapped.Message)
}
