package pluginhost

// 插件宿主生命周期的单元测试（host.go）。
//
// 这些用例**不加载任何原生 DLL**（race 构建下不能加载 Go c-shared 插件，
// 而且 CI 上未必有编译好的插件），只覆盖纯 Go 的装载/卸载路径。
//
// 关键不变量：
//   - 卸载没装过的路径返回 false，且**不 panic**；
//   - 装载失败（文件不存在）返回明确错误，宿主**不把它记成已加载**。

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHostUnloadUnknownPath 验证卸载未加载路径是安全的。
func TestHostUnloadUnknownPath(t *testing.T) {
	h := New(nil)
	require.NotNil(t, h)

	assert.NotPanics(t, func() {
		assert.False(t, h.UnloadPath("从未加载过的路径"), "卸载未加载的路径应返回 false")
		assert.False(t, h.UnloadPath("从未加载过的路径"), "重复卸载仍应返回 false")
		assert.False(t, h.UnloadPath(""), "空路径也应安全返回 false")
	})
}

// TestHostLoadMissingFileReportsError 验证装载不存在的文件会报错。
func TestHostLoadMissingFileReportsError(t *testing.T) {
	h := New(nil)
	missing := filepath.Join(t.TempDir(), "不存在的插件.dll")

	var handle *Handle
	var err error
	require.NotPanics(t, func() {
		handle, err = h.Load(missing)
	}, "装载不存在的文件不应 panic")
	require.Error(t, err, "装载不存在的文件应报错")
	assert.Nil(t, handle)

	// 失败后不能把它记成已加载。
	assert.False(t, h.UnloadPath(missing), "装载失败的路径不应被记为已加载")
}

// TestHostShutdownAllWithoutPlugins 验证没有插件时关停是安全的。
func TestHostShutdownAllWithoutPlugins(t *testing.T) {
	h := New(nil)
	assert.NotPanics(t, func() {
		h.ShutdownAll()
		h.ShutdownAll()
	})
}

// TestHostLoadNonLibraryFile 验证装载一个非动态库文件会报错而不是崩掉。
func TestHostLoadNonLibraryFile(t *testing.T) {
	h := New(nil)
	notALib := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(notALib, []byte("这不是一个动态库"), 0o644))

	var handle *Handle
	var err error
	require.NotPanics(t, func() {
		handle, err = h.Load(notALib)
	}, "装载非动态库文件不应 panic")
	require.Error(t, err, "装载非动态库文件应报错")
	assert.Nil(t, handle)
	assert.False(t, h.UnloadPath(notALib))
}
