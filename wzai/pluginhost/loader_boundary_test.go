package pluginhost

// 插件调用边界的单元测试（boundary.go）。
//
// 这些用例**不加载任何原生 DLL**（race 构建下不能加载 Go c-shared 插件，
// 而且 CI 上未必有编译好的插件），只覆盖纯 Go 的 panic 兜底路径。
//
// 关键不变量：
//   - 插件在调用过程中 panic 时，边界必须把它转成 error，宿主进程继续存活；
//   - 错误信息与日志里要能看出是哪个插件、哪个方法炸了。

import (
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPluginBoundaryContainsPanic 验证边界包装会把 panic 转成 error。
//
// pluginBoundary 是所有加载器（Windows / Unix / 占位实现）与
// Handle.callPlugin 共用的兜底包装，因此在这里直接验证它的语义。
func TestPluginBoundaryContainsPanic(t *testing.T) {
	var got string
	var err error

	require.NotPanics(t, func() {
		got, err = pluginBoundary("demo.dll", "plugin.register", slog.Default(), func() (string, error) {
			panic("插件内部爆炸")
		})
	}, "插件 panic 不应逃出边界")

	require.Error(t, err, "panic 应被转换成 error")
	assert.Empty(t, got, "panic 后返回值应被清零")
	assert.Contains(t, err.Error(), "demo.dll", "错误信息应包含插件路径")
	assert.Contains(t, err.Error(), "plugin.register", "错误信息应包含调用方法")
	assert.Contains(t, err.Error(), "插件内部爆炸", "错误信息应保留 panic 原因")
}

// TestPluginBoundaryPassesThroughResult 验证正常调用不受边界影响。
func TestPluginBoundaryPassesThroughResult(t *testing.T) {
	got, err := pluginBoundary("demo.dll", "plugin.register", nil, func() (string, error) {
		return `{"name":"demo"}`, nil
	})
	require.NoError(t, err)
	assert.Equal(t, `{"name":"demo"}`, got)
}

// TestHandleCallPluginPanicContainedViaPublicAPI 验证：插件 panic 时，
// 通过公开 API（Handle.CallPlugin / Register / Setup）不会 panic，
// 而是返回可处理的 error。
func TestHandleCallPluginPanicContainedViaPublicAPI(t *testing.T) {
	imp := &InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			panic("插件内部爆炸: " + method)
		},
	}
	h := NewInMemory(imp)

	var err error
	require.NotPanics(t, func() {
		_, err = h.Register()
	}, "注册期 panic 不应逃出公开 API")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "panic", "错误信息应说明发生了 panic")

	require.NotPanics(t, func() {
		err = h.Setup(json.RawMessage(`{}`))
	}, "setup 期 panic 不应逃出公开 API")
	require.Error(t, err)

	require.NotPanics(t, func() {
		_, err = h.CallPlugin("custom.method", nil)
	}, "call 期 panic 不应逃出公开 API")
	require.Error(t, err)
}
