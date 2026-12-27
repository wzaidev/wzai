package wzai_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	servicewebui "github.com/wzai/wzai/service/webui"
)

type fakeHumanHealthService struct{}

func (fakeHumanHealthService) Health() map[string]any {
	return map[string]any{
		"plugin":  "human",
		"loaded":  true,
		"running": true,
		"status":  "running",
	}
}

// TestHumanCorePluginCannotBeHotUnloadedOrReloaded 证明 human 在运行时与
// WebUI 桥接层都被保护：热卸载/重载会返回明确错误，human cleanup 不执行，
// 其服务与其它插件/共享服务不受影响；只有进程关闭时才执行 cleanup。
func TestHumanCorePluginCannotBeHotUnloadedOrReloaded(t *testing.T) {
	dir := t.TempDir()
	cfg := `prefix: "."
plugin_configs:
  webui:
    enabled: false
  human:
    enabled: true
    instance_dir: human
    operators:
      - onebotv11:42
      - onebotv11:43
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(cfg), 0o644))

	var humanCleanups, otherCleanups atomic.Int32
	rt, err := wzai.Start(wzai.Options{
		CWD: dir,
		BuiltinPlugins: []wzai.Plugin{
			wzai.DefinePlugin(wzai.Plugin{
				Name: "human",
				Setup: func(ctx *wzai.Context) (func(), error) {
					_ = ctx.AddService("human", fakeHumanHealthService{}, false)
					_ = ctx.AddService("core-db", "shared-db", false)
					return func() { humanCleanups.Add(1) }, nil
				},
			}),
			wzai.DefinePlugin(wzai.Plugin{
				Name: "other",
				Setup: func(ctx *wzai.Context) (func(), error) {
					_ = ctx.AddService("other", "ok", false)
					return func() { otherCleanups.Add(1) }, nil
				},
			}),
		},
	})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()

	assert.ErrorIs(t, rt.Plugins().Disable("human"), wzai.ErrHumanCorePlugin)
	assert.ErrorIs(t, rt.Plugins().Reload("human"), wzai.ErrHumanCorePlugin)

	svc, ok := rt.GetService("webui")
	require.True(t, ok)
	web, ok := svc.(*servicewebui.Service)
	require.True(t, ok)
	require.NotNil(t, web.Bridge)
	assert.ErrorIs(t, web.Bridge.DisablePlugin("human"), wzai.ErrHumanCorePlugin)
	assert.ErrorIs(t, web.Bridge.ReloadPlugin("human"), wzai.ErrHumanCorePlugin)

	assert.True(t, rt.Plugins().IsLoaded("human"), "human 必须仍然加载")
	assert.True(t, rt.Plugins().IsLoaded("other"), "其它插件不应受影响")
	_, ok = rt.GetService("human")
	assert.True(t, ok, "human 服务不应被注销")
	_, ok = rt.GetService("core-db")
	assert.True(t, ok, "共享 DB 服务不应被关闭/注销")
	assert.Equal(t, int32(0), humanCleanups.Load(), "被拒绝的卸载不得执行 human cleanup")
	assert.Equal(t, int32(0), otherCleanups.Load())

	// 框架配置只读摘要包含非敏感 human 配置，名单只暴露数量。
	fw := web.Bridge.FrameworkConfig()
	humanSummary, ok := fw["human"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, humanSummary["enabled"])
	assert.Equal(t, "human", humanSummary["instance_dir"])
	assert.Equal(t, 2, humanSummary["operators_count"])
	_, hasRawOperators := humanSummary["operators"]
	assert.False(t, hasRawOperators, "不应暴露原始 operators 名单")

	// 正常关闭路径允许卸载 human 并执行 cleanup。
	rt.Stop("test")
	assert.Equal(t, int32(1), humanCleanups.Load())
	assert.Equal(t, int32(1), otherCleanups.Load())
}

type stopOrderAdapter struct {
	name   string
	onStop func()
}

func (a *stopOrderAdapter) Name() string { return a.name }
func (a *stopOrderAdapter) Start(*core.AdapterContext) error {
	return nil
}
func (a *stopOrderAdapter) Stop(reason string) error {
	if a.onStop != nil {
		a.onStop()
	}
	return nil
}

// TestRuntimeStopStopsAdaptersBeforePlugins 验证 Stop 先停 adapter/消息入口，
// 再卸载插件，避免插件 cleanup 时仍有 adapter 在运行。
func TestRuntimeStopStopsAdaptersBeforePlugins(t *testing.T) {
	const adapterName = "stoporderadapter"
	var order []string
	core.RegisterAdapter(core.AdapterDefinition{
		Name:       adapterName,
		Version:    "1",
		APIVersion: 1,
		Create: func(core.AdapterCreateContext) (core.Adapter, error) {
			return &stopOrderAdapter{
				name:   adapterName,
				onStop: func() { order = append(order, "adapter") },
			}, nil
		},
	})

	dir := t.TempDir()
	cfg := `prefix: "."
adapters:
  stoporderadapter: {}
plugin_configs:
  webui:
    enabled: false
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(cfg), 0o644))

	rt, err := wzai.Start(wzai.Options{
		CWD: dir,
		BuiltinPlugins: []wzai.Plugin{
			wzai.DefinePlugin(wzai.Plugin{
				Name: "orderplugin",
				Setup: func(ctx *wzai.Context) (func(), error) {
					return func() { order = append(order, "plugin") }, nil
				},
			}),
		},
	})
	require.NoError(t, err)
	require.True(t, rt.AdapterRunning(adapterName))
	rt.Stop("test")
	require.Equal(t, []string{"adapter", "plugin"}, order)
}

// TestWebUIHealthAggregatesRuntimeState 验证 RuntimeBridge 汇总 human 状态、
// adapter 数量与 webui 状态，并由公开 /api/health 合并返回。
func TestWebUIHealthAggregatesRuntimeState(t *testing.T) {
	const adapterName = "healthcountadapter"
	core.RegisterAdapter(core.AdapterDefinition{
		Name:       adapterName,
		Version:    "1",
		APIVersion: 1,
		Create: func(core.AdapterCreateContext) (core.Adapter, error) {
			return &stopOrderAdapter{name: adapterName}, nil
		},
	})

	dir := t.TempDir()
	cfg := `prefix: "."
adapters:
  healthcountadapter: {}
plugin_configs:
  webui:
    enabled: false
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(cfg), 0o644))

	rt, err := wzai.Start(wzai.Options{
		CWD: dir,
		BuiltinPlugins: []wzai.Plugin{
			wzai.DefinePlugin(wzai.Plugin{
				Name: "human",
				Setup: func(ctx *wzai.Context) (func(), error) {
					_ = ctx.AddService("human", fakeHumanHealthService{}, false)
					return nil, nil
				},
			}),
		},
	})
	require.NoError(t, err)
	defer rt.Stop("test")

	svc, ok := rt.GetService("webui")
	require.True(t, ok)
	web, ok := svc.(*servicewebui.Service)
	require.True(t, ok)
	require.NotNil(t, web.Bridge)
	require.NotNil(t, web.Bridge.Health)

	health := web.Bridge.Health()
	human, ok := health["human"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, human["running"])
	assert.Equal(t, 1, health["adapters"])
	detail, ok := health["adapters_detail"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 1, detail["running"])
	webuiInfo, ok := health["webui"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, false, webuiInfo["enabled"])

	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var env struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.Equal(t, 0, env.Code)
	assert.Equal(t, true, env.Data["ok"])
	_, ok = env.Data["human"].(map[string]any)
	assert.True(t, ok, "公开 health 应包含 human 状态")
	assert.Equal(t, float64(1), env.Data["adapters"])
	_, ok = env.Data["webui"].(map[string]any)
	assert.True(t, ok, "公开 health 应包含 webui 状态")
}
