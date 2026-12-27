package pluginhost

// Handle 的边界行为测试（host.go）。
//
// 这些用例**不加载任何原生 DLL**（race 构建下不能加载 Go c-shared 插件，
// 而且 CI 上未必有编译好的插件），只覆盖纯 Go 的句柄状态机。
//
// 关键不变量：
//   - 从未装载成功（lib == nil）的句柄，调用插件方法必须返回明确错误，
//     不能 nil 解引用 panic，也不能假装成功；
//   - 关闭（Unload）是幂等的：重复关闭不 panic，且关闭后句柄自报已关闭。

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHandleCallPluginWithoutLibrary 验证：从未装载成功的句柄在调用插件方法时
// 返回明确错误，而不是 panic 或静默成功。
func TestHandleCallPluginWithoutLibrary(t *testing.T) {
	// 直接构造一个没有 lib、也没有 callPluginFn 覆盖的句柄：
	// 这正是「装载失败但句柄仍被拿到」的形态。
	h := &Handle{path: "不存在的插件.dll"}

	// Register：必须报错，不能 panic。
	var info PluginInfo
	var err error
	require.NotPanics(t, func() {
		info, err = h.Register()
	}, "未装载的句柄执行 Register 不应 panic")
	require.Error(t, err, "未装载的句柄执行 Register 应报错")
	assert.Empty(t, info.Name, "注册失败时不应返回插件名")

	// Setup：必须报错。
	require.NotPanics(t, func() {
		err = h.Setup(json.RawMessage(`{}`))
	}, "未装载的句柄执行 Setup 不应 panic")
	require.Error(t, err, "未装载的句柄执行 Setup 应报错")

	// CallPlugin：必须报错，且错误信息要能说明「没有装载原生库」。
	var raw json.RawMessage
	require.NotPanics(t, func() {
		raw, err = h.CallPlugin("custom.method", nil)
	}, "未装载的句柄执行 CallPlugin 不应 panic")
	require.Error(t, err, "未装载的句柄执行 CallPlugin 应报错")
	assert.Empty(t, raw, "调用失败时不应返回内容")
	assert.Contains(t, err.Error(), "no native library loaded",
		"错误信息应说明句柄没有装载原生库")

	// DispatchEvent 内部忽略错误，但同样不能 panic。
	require.NotPanics(t, func() {
		h.DispatchEvent(json.RawMessage(`{"type":"message"}`))
	}, "未装载的句柄执行 DispatchEvent 不应 panic")
}

// TestHandleCloseIsIdempotent 验证：重复关闭句柄是安全的，且关闭后句柄自报已关闭。
func TestHandleCloseIsIdempotent(t *testing.T) {
	h := &Handle{path: "不存在的插件.dll"}
	require.False(t, h.Closed(), "新建句柄不应是已关闭状态")

	assert.NotPanics(t, func() {
		h.Unload()
		h.Unload()
		h.Unload()
	}, "重复关闭句柄不应 panic")

	assert.True(t, h.Closed(), "关闭后句柄应自报已关闭")

	// 关闭之后再调用插件方法必须被拒绝（返回错误，而不是 panic）。
	require.NotPanics(t, func() {
		_, err := h.CallPlugin("custom.method", nil)
		require.Error(t, err, "已关闭的句柄应拒绝调用")
		assert.Contains(t, err.Error(), "closed", "错误信息应说明句柄已关闭")
	}, "已关闭的句柄执行调用不应 panic")
}
