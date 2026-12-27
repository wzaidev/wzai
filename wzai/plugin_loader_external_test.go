package wzai

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestExternalConfigDefaultsPriorityAndDisable(t *testing.T) {
	dir := t.TempDir()
	yamlCfg := `prefix: "."
external:
  default_on:
    config:
      greeting: hi
  explicit_off:
    enabled: false
    config:
      greeting: bye
  prioritized:
    priority: 7
    config:
      n: 1
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(yamlCfg), 0o644))

	cfg, err := LoadConfig(dir)
	require.NoError(t, err)
	assert.True(t, cfg.External["default_on"].Enabled, "缺省 enabled 应视为启用")
	assert.False(t, cfg.External["explicit_off"].Enabled, "显式 enabled:false 应禁用")
	assert.True(t, cfg.External["prioritized"].Enabled)

	r := &Runtime{cfg: cfg, cwd: dir, logger: discardLogger()}
	assert.False(t, r.externalDisabled("default_on"))
	assert.True(t, r.externalDisabled("explicit_off"))
	assert.False(t, r.externalDisabled("prioritized"))
	assert.False(t, r.externalDisabled("not_configured"))

	assert.Equal(t, map[string]any{"greeting": "hi"}, r.externalConfig("default_on"))
	assert.Empty(t, r.externalConfig("not_configured"))

	newHandle := func() *pluginhost.Handle {
		return pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
			Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage(`{"ok":true}`), nil
			},
		})
	}

	h1 := newHandle()
	defer h1.Unload()
	p1 := r.wrapExternalPlugin(pluginhost.PluginInfo{Name: "prioritized", Version: "1"}, h1)
	assert.Equal(t, 7, p1.Priority, "配置中的 priority 应应用到外部插件")

	h2 := newHandle()
	defer h2.Unload()
	p2 := r.wrapExternalPlugin(pluginhost.PluginInfo{Name: "default_on", Version: "1"}, h2)
	assert.Equal(t, 100, p2.Priority, "未配置 priority 时应回落到默认 100")
}

func TestExternalConfigJSONDefaults(t *testing.T) {
	dir := t.TempDir()
	jsonCfg := `{"external":{"json_default":{"config":{"a":1}},"json_off":{"enabled":false}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "mioku.json"), []byte(jsonCfg), 0o644))

	cfg, err := LoadConfig(dir)
	require.NoError(t, err)
	assert.True(t, cfg.External["json_default"].Enabled, "JSON 缺省 enabled 也应启用")
	assert.False(t, cfg.External["json_off"].Enabled)
	r := &Runtime{cfg: cfg, cwd: dir, logger: discardLogger()}
	assert.False(t, r.externalDisabled("json_default"))
	assert.True(t, r.externalDisabled("json_off"))
}

func TestExternalPluginSetupErrorReportedAndShutdownDelivered(t *testing.T) {
	dir := t.TempDir()
	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()

	var shutdowns atomic.Int32
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodPluginSetup:
				return json.RawMessage(`{"error":"invalid token"}`), nil
			case pluginabi.MethodPluginShutdown:
				shutdowns.Add(1)
				return json.RawMessage(`{"ok":true}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := pluginhost.NewInMemory(imp)
	p := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: "ext_setup_fail", Version: "1"}, h)
	err = rt.LoadPluginForTest(p)
	require.Error(t, err, "plugin.setup 返回 error 应被当作 setup 失败")
	assert.Contains(t, err.Error(), "invalid token")
	assert.True(t, h.Closed(), "setup 失败后句柄应被关闭")
	assert.Equal(t, int32(1), shutdowns.Load(), "setup 失败卸载时也应送达一次 plugin.shutdown")
}

func TestExternalPluginCleanupDeliversShutdownOnce(t *testing.T) {
	dir := t.TempDir()
	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()

	var shutdownA, shutdownB atomic.Int32
	makeImp := func(counter *atomic.Int32) *pluginhost.InMemoryPlugin {
		return &pluginhost.InMemoryPlugin{
			Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
				switch method {
				case pluginabi.MethodPluginShutdown:
					counter.Add(1)
				}
				return json.RawMessage(`{"ok":true}`), nil
			},
		}
	}

	hA := pluginhost.NewInMemory(makeImp(&shutdownA))
	pA := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: "ext_disable", Version: "1"}, hA)
	require.NoError(t, rt.LoadPluginForTest(pA))
	require.NoError(t, rt.Plugins().Disable("ext_disable"))
	assert.Equal(t, int32(1), shutdownA.Load(), "运行期停用应送达一次 plugin.shutdown")
	assert.True(t, hA.Closed())
	require.Error(t, rt.Plugins().Disable("ext_disable"))
	assert.Equal(t, int32(1), shutdownA.Load(), "重复停用不得再次送达")

	hB := pluginhost.NewInMemory(makeImp(&shutdownB))
	pB := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: "ext_stop", Version: "1"}, hB)
	require.NoError(t, rt.LoadPluginForTest(pB))

	rt.Stop("shutdown")
	assert.Equal(t, int32(1), shutdownB.Load(), "宿主停止应送达一次 plugin.shutdown")
	assert.True(t, hB.Closed())
}
