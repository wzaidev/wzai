package pluginhost

// 宿主装载失败与插件调用失败的行为测试（host.go）。
//
// 这些用例**不加载任何原生 DLL**（race 构建下不能把 Go c-shared 插件装进
// 测试进程），而是走宿主自带的接缝：
//   - 装载接缝：注入假的“打开动态库 + ABI 握手”，驱动 Load 的完整判定流程；
//   - 调用接缝：InMemoryPlugin（进程内插件实现）。
//
// 两条关键不变量：
//   1. ABI 版本错位的插件必须在装载阶段被拒绝，错误信息里同时给出宿主与
//      插件的版本号，而且**不得被登记成已加载**（也不得留下全局 slot 记录）；
//   2. 插件调用失败（返回错误）或插件内部 panic，都必须被转成 error 上报，
//      宿主状态不被污染：句柄没有被误关、下一次调用照常可用。

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/pluginabi"
)

// stubNativeLoader 替换装载器的两个接缝，并在测试结束后恢复原值。
func stubNativeLoader(t *testing.T,
	open func(path string) (*nativeLib, error),
	handshake func(lib *nativeLib, hostAPI *hostAPIRaw) (*pluginAPIRaw, error),
) {
	t.Helper()
	oldOpen, oldHandshake := openPluginLib, handshakeABI
	openPluginLib = open
	handshakeABI = handshake
	t.Cleanup(func() {
		openPluginLib = oldOpen
		handshakeABI = oldHandshake
	})
}

// hostSlotCount 返回当前登记的 host slot 数量。
func hostSlotCount() int {
	hostSlotsMu.Lock()
	defer hostSlotsMu.Unlock()
	return len(hostSlots)
}

// TestLoadRejectsIncompatibleABI 验证 ABI 版本错位的插件被拒绝且不被登记。
func TestLoadRejectsIncompatibleABI(t *testing.T) {
	const pluginPath = "版本错位插件.dll"

	// 注入假装载器：握手成功，但插件声明的 ABI 版本与宿主不一致。
	stubNativeLoader(t,
		func(path string) (*nativeLib, error) {
			return &nativeLib{path: path}, nil
		},
		func(lib *nativeLib, hostAPI *hostAPIRaw) (*pluginAPIRaw, error) {
			return &pluginAPIRaw{abi: pluginabi.ABIVersion + 1}, nil
		},
	)

	host := New(nil)
	slotsBefore := hostSlotCount()

	var handle *Handle
	var err error
	require.NotPanics(t, func() {
		handle, err = host.Load(pluginPath)
	}, "装载失败不应 panic")
	require.Error(t, err, "ABI 版本错位的插件必须被拒绝")
	require.Nil(t, handle, "被拒绝的插件不得返回句柄")

	// 错误信息必须点名版本不兼容，并把双方的版本号都写出来。
	assert.Contains(t, err.Error(), "abi version mismatch", "错误信息应说明是版本不匹配")
	assert.Contains(t, err.Error(), fmt.Sprintf("host=%d", pluginabi.ABIVersion),
		"错误信息应给出宿主 ABI 版本")
	assert.Contains(t, err.Error(), fmt.Sprintf("plugin=%d", pluginabi.ABIVersion+1),
		"错误信息应给出插件 ABI 版本")
	assert.Contains(t, err.Error(), pluginPath, "错误信息应指出是哪个插件")

	// 不得被登记成已加载。
	host.mu.Lock()
	_, registered := host.loaded[pluginPath]
	host.mu.Unlock()
	assert.False(t, registered, "被拒绝的插件不得出现在已加载表里")
	assert.False(t, host.UnloadPath(pluginPath), "被拒绝的插件不应能被卸载")

	// 失败也不能留下全局 slot 记录（否则每次失败装载都会泄漏一条）。
	assert.Equal(t, slotsBefore, hostSlotCount(), "装载失败不得泄漏 host slot")
}

// TestCallPluginFailureDoesNotCorruptHostState 验证调用失败/插件 panic 不污染宿主状态。
func TestCallPluginFailureDoesNotCorruptHostState(t *testing.T) {
	imp := &InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case "boom.method":
				panic("插件内部爆炸")
			case "fail.method":
				return nil, errors.New("插件业务错误")
			default:
				return json.RawMessage(`{"name":"demo","version":"1.0.0"}`), nil
			}
		},
	}
	handle := NewInMemory(imp)

	// 插件内部 panic：必须转成 error，而不是掀翻宿主。
	var raw json.RawMessage
	var err error
	require.NotPanics(t, func() {
		raw, err = handle.CallPlugin("boom.method", nil)
	}, "插件 panic 不应逃出宿主")
	require.Error(t, err, "插件 panic 必须被转换成 error")
	assert.Contains(t, err.Error(), "panic", "错误信息应说明发生了 panic")
	assert.Empty(t, raw, "失败调用不得返回半截结果")

	// 插件返回普通错误：如实上抛，且不返回内容。
	require.NotPanics(t, func() {
		raw, err = handle.CallPlugin("fail.method", nil)
	}, "插件错误不应引发 panic")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "插件业务错误", "错误信息应保留插件原始原因")
	assert.Empty(t, raw)

	// 宿主状态没被污染：句柄没被误关，下一次调用照常可用。
	assert.False(t, handle.Closed(), "调用失败不得把句柄误判为已关闭")

	info, err := handle.Register()
	require.NoError(t, err, "失败之后宿主仍应能正常调用插件")
	assert.Equal(t, "demo", info.Name)
	assert.Equal(t, "1.0.0", info.Version)

	require.NoError(t, handle.Setup(json.RawMessage(`{}`)), "失败之后的调用同样应成功")
}
