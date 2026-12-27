package runner

// 插件 Runner 的单元测试（runner.go）。
//
// 覆盖：环境变量解析、插件目录校验、Runner 的生命周期（Stop/Close 幂等）。
// 这些是宿主拉起第三方插件进程的入口，解析错了会让插件**静默不加载**。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// TestOptionsFromEnvDefaults 验证未设置环境变量时的默认值。
func TestOptionsFromEnvDefaults(t *testing.T) {
	// 清空可能残留的环境变量。
	for _, key := range []string{
		pluginruntime.EnvIPCAddress, pluginruntime.EnvSessionToken,
		pluginruntime.EnvPluginDirs, pluginruntime.EnvHostVersion,
		pluginruntime.EnvRunnerGroup, pluginruntime.EnvBlockedPluginReasons,
	} {
		t.Setenv(key, "")
	}

	opts := OptionsFromEnv()
	assert.Equal(t, "stdio", opts.Address, "缺省应走 stdio")
	assert.Empty(t, opts.SessionToken)
	assert.Empty(t, opts.PluginDirs)
	assert.Equal(t, pluginruntime.GroupThirdParty, opts.RunnerGroup)
	assert.Nil(t, opts.BlockedPluginReasons)
}

// TestOptionsFromEnvReadsValues 验证环境变量被正确解析。
func TestOptionsFromEnvReadsValues(t *testing.T) {
	dirs := strings.Join([]string{"/tmp/a", "/tmp/b"}, string(os.PathListSeparator))
	t.Setenv(pluginruntime.EnvIPCAddress, "127.0.0.1:9999")
	t.Setenv(pluginruntime.EnvSessionToken, "tok-123")
	t.Setenv(pluginruntime.EnvPluginDirs, dirs)
	t.Setenv(pluginruntime.EnvHostVersion, "1.2.3")
	t.Setenv(pluginruntime.EnvRunnerGroup, "custom-group")
	t.Setenv(pluginruntime.EnvBlockedPluginReasons, `{"bad":"原因"}`)

	opts := OptionsFromEnv()
	assert.Equal(t, "127.0.0.1:9999", opts.Address)
	assert.Equal(t, "tok-123", opts.SessionToken)
	assert.Equal(t, []string{"/tmp/a", "/tmp/b"}, opts.PluginDirs)
	assert.Equal(t, "1.2.3", opts.HostVersion)
	assert.Equal(t, "custom-group", opts.RunnerGroup)
	require.NotNil(t, opts.BlockedPluginReasons)
	assert.Equal(t, "原因", opts.BlockedPluginReasons["bad"])
}

// TestParseJSONMapInvalid 验证非法 JSON 被忽略而不是让启动崩掉。
func TestParseJSONMapInvalid(t *testing.T) {
	assert.Nil(t, parseJSONMap(""))
	assert.Nil(t, parseJSONMap("{不是合法 JSON"))
	assert.Equal(t, map[string]string{"a": "b"}, parseJSONMap(`{"a":"b"}`))
}

// TestSplitPathList 验证路径列表解析。
func TestSplitPathList(t *testing.T) {
	assert.Nil(t, splitPathList(""))
	sep := string(os.PathListSeparator)
	assert.Equal(t, []string{"a", "b"}, splitPathList("a"+sep+"b"))
	assert.Equal(t, []string{"a"}, splitPathList("a"))
}

// TestValidatePluginDirMissing 验证目录不存在时给出明确错误。
func TestValidatePluginDirMissing(t *testing.T) {
	manifest, entries, err := ValidatePluginDir(filepath.Join(t.TempDir(), "不存在"), "1.0.0", "1.0.0", false)
	require.Error(t, err, "不存在的目录应报错")
	assert.Nil(t, manifest)
	assert.Empty(t, entries)
}

// TestValidatePluginDirInvalidManifest 验证 manifest 不合法时给出明确错误。
func TestValidatePluginDirInvalidManifest(t *testing.T) {
	dir := t.TempDir()
	// 写一个不合法的 manifest（缺必填字段）。
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0o644))

	manifest, _, err := ValidatePluginDir(dir, "1.0.0", "1.0.0", false)
	require.Error(t, err)
	assert.Nil(t, manifest)
}

// validManifest 造一份合法的 _manifest.json 内容。
func validManifest() []byte {
	return []byte(`{
  "manifest_version": 2,
  "name": "Demo",
  "description": "演示插件",
  "license": "MIT",
  "id": "github.example.demo",
  "version": "1.0.0",
  "author": {"name": "Someone", "url": "https://example.com"},
  "urls": {"repository": "https://example.com/repo"},
  "host_application": {"min_version": "1.0.0", "max_version": "2.0.0"},
  "sdk": {"min_version": "1.0.0", "max_version": "2.0.0"},
  "i18n": {"default_locale": "zh-CN"}
}`)
}

// TestValidatePluginDirReturnsEntryFiles 验证返回的是**入口文件路径**。
//
// 之前这个函数算出了 entries 却把它丢掉、返回了错误列表，
// 与它自己的注释完全不符 —— 调用方拿到的「入口文件」其实是错误信息。
func TestValidatePluginDirReturnsEntryFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "_manifest.json"), validManifest(), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "plugin.py"), []byte("# 入口"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "webui.json"), []byte("{}"), 0o644))

	manifest, entries, err := ValidatePluginDir(dir, "1.0.0", "1.0.0", false)
	require.NoError(t, err)
	require.NotNil(t, manifest)
	assert.Equal(t, "github.example.demo", manifest.ID)

	require.Len(t, entries, 2, "应返回目录内的入口文件路径")
	assert.Contains(t, entries, filepath.Join(dir, "plugin.py"))
	assert.Contains(t, entries, filepath.Join(dir, "webui.json"))
}

// TestRunnerStopIsIdempotent 验证 Stop/Close 可重复调用。
func TestRunnerStopIsIdempotent(t *testing.T) {
	r := New(Options{Address: "stdio"})
	require.NotNil(t, r)

	assert.NotPanics(t, func() {
		assert.NoError(t, r.Stop("first"))
		assert.NoError(t, r.Stop("second"))
		r.Close()
		r.Close()
	})
}

// TestRunnerDoneClosedAfterStop 验证 Stop 后 Done 通道被关闭。
func TestRunnerDoneClosedAfterStop(t *testing.T) {
	r := New(Options{Address: "stdio"})
	select {
	case <-r.Done():
		t.Fatal("刚创建的 Runner 不应已停止")
	default:
	}

	require.NoError(t, r.Stop("test"))
	select {
	case <-r.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Stop 后 Done 应被关闭")
	}
}

// TestRegisterHandlerBeforeConnect 验证未连接时注册处理器不 panic。
func TestRegisterHandlerBeforeConnect(t *testing.T) {
	r := New(Options{Address: "stdio"})
	assert.NotPanics(t, func() {
		r.RegisterHandler("plugin-x", "component", func(ctx context.Context, args map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		})
	})
}
