package pluginhost

// ABI 版本校验的单元测试（host.go）。
//
// 关键回归点：宿主装载插件时**必须**比对插件声明的 ABI 版本。
// 以前从来不比对 —— 版本错位的插件会被直接加载，
// 之后表现为难以定位的崩溃或数据错乱，而不是一句明确的
// 「ABI 版本不兼容」。
//
// 真正的 DLL 装载需要原生插件（且 race 构建下不能加载 Go c-shared 插件），
// 所以这里针对校验逻辑本身做测试；pluginabi 包的协商语义另有测试覆盖。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/pluginabi"
)

// TestCheckPluginABI accepts the host version 验证版本一致时放行。
func TestCheckPluginABI(t *testing.T) {
	require.NoError(t, checkPluginABI(pluginabi.ABIVersion))
}

// TestCheckPluginABIRejectsMismatch 验证版本不一致时被拒绝。
func TestCheckPluginABIRejectsMismatch(t *testing.T) {
	err := checkPluginABI(pluginabi.ABIVersion + 1)
	require.Error(t, err, "版本不一致必须拒绝装载")
	assert.ErrorIs(t, err, pluginabi.ErrABIVersionMismatch)
	// 错误信息里要带上两边的版本号，便于定位。
	assert.Contains(t, err.Error(), "abi version mismatch")
}

// TestCheckPluginABIRejectsOlderVersion 验证更旧的 ABI 也被拒绝。
//
// ABI 结构体布局变了就意味着旧插件无法工作 —— ABI 必须**完全一致**，
// 不像 schema 那样允许更旧。
func TestCheckPluginABIRejectsOlderVersion(t *testing.T) {
	if pluginabi.ABIVersion == 0 {
		t.Skip("ABI 版本为 0，无法构造更旧的版本")
	}
	err := checkPluginABI(pluginabi.ABIVersion - 1)
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrABIVersionMismatch)
}

// TestCheckPluginABIRejectsZero 验证 0（插件没填版本）被拒绝。
func TestCheckPluginABIRejectsZero(t *testing.T) {
	if pluginabi.ABIVersion == 0 {
		t.Skip("宿主 ABI 版本本身就是 0")
	}
	err := checkPluginABI(0)
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrABIVersionMismatch)
}
