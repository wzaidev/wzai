package wzai

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
)

type bundleDispatchRecord struct {
	Adapter string `json:"adapter"`
	Method  string `json:"method"`
	Payload string `json:"payload"`
}

func makeBundleInMemoryPlugin(reg string, mu *sync.Mutex, records *[]string, rootShutdowns *int32) *pluginhost.InMemoryPlugin {
	return &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodPluginRegister:
				return json.RawMessage(reg), nil
			case pluginabi.MethodPluginShutdown:
				if rootShutdowns != nil {
					atomic.AddInt32(rootShutdowns, 1)
				}
				return json.RawMessage(`{"result":"root-stopped"}`), nil
			case pluginabi.MethodBundleDispatch:
				var d bundleDispatchRecord
				if err := json.Unmarshal(payload, &d); err != nil {
					return json.RawMessage(`{"error":"bad bundle payload"}`), nil
				}
				if mu != nil && records != nil {
					mu.Lock()
					*records = append(*records, d.Adapter+":"+d.Method)
					mu.Unlock()
				}
				switch d.Method {
				case pluginabi.MethodAdapterValidate:
					return json.RawMessage(`{"result":"ok"}`), nil
				case pluginabi.MethodAdapterStart:
					return json.RawMessage(`{"result":"ok","host":[{"id":"conn-` + d.Adapter + `","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"bot-` + d.Adapter + `","nickname":"N"}}]}`), nil
				case pluginabi.MethodAdapterStop:
					return json.RawMessage(`{"result":"ok"}`), nil
				case pluginabi.MethodAdapterSend:
					return json.RawMessage(`{"result":{"message_id":"` + d.Adapter + `-m1"}}`), nil
				case pluginabi.MethodAdapterPoll:
					return json.RawMessage(`{"host":[]}`), nil
				case pluginabi.MethodPluginShutdown:
					return json.RawMessage(`{"result":"adapter-stopped"}`), nil
				}
				return json.RawMessage(`{"result":"ok"}`), nil
			}
			return json.RawMessage(`{"error":"unknown"}`), nil
		},
	}
}

func TestScanBundleRegistersAdaptersIndependentlyAndRescanReusesLibrary(t *testing.T) {
	dir := t.TempDir()
	extDir := filepath.Join(dir, "plugins_ext")
	require.NoError(t, os.MkdirAll(extDir, 0o755))
	bundlePath := filepath.Join(extDir, "wzai-adapters.dll")
	require.NoError(t, os.WriteFile(bundlePath, []byte("fake dll"), 0o644))

	alpha := uniqueAdapterName("bundlealpha")
	beta := uniqueAdapterName("bundlebeta")
	reg := `{"name":"wzai-adapters","kind":"bundle","version":"1.0.0","description":"bundle","adapters":[
		{"name":"` + alpha + `","version":"1.2.3","description":"alpha","permissions":["events","adapter","network"],"schema":{"instance_fields":[{"key":"alpha_key","type":"text"}]}},
		{"name":"` + beta + `","version":"2.0.0","description":"beta","permissions":["events","adapter"],"schema":{"instance_fields":[{"key":"beta_key","type":"text"}]}}
	]}`

	var mu sync.Mutex
	var records []string
	var rootShutdowns int32
	var loadCount int32

	oldLoader := loadExternalPluginHandle
	loadExternalPluginHandle = func(host *pluginhost.Host, path string) (*pluginhost.Handle, error) {
		atomic.AddInt32(&loadCount, 1)
		assert.Equal(t, bundlePath, path)
		return pluginhost.NewInMemory(makeBundleInMemoryPlugin(reg, &mu, &records, &rootShutdowns)), nil
	}
	t.Cleanup(func() { loadExternalPluginHandle = oldLoader })

	r := &Runtime{
		cwd:    dir,
		cfg:    &core.Config{ExternalDir: extDir},
		logger: discardLogger(),
	}
	plugins := r.scanExternalPlugins()
	assert.Empty(t, plugins, "bundle root is not registered as a regular plugin")

	// beta has only basic permissions and is registered independently; alpha
	// declares network and is pending, so it is skipped and its derived handle
	// released without unloading the shared library.
	_, alphaExists := core.GetAdapterDefinition(alpha)
	assert.False(t, alphaExists, "pending sensitive adapter must not register yet")
	defBeta, betaExists := core.GetAdapterDefinition(beta)
	require.True(t, betaExists, "basic-permission adapter in same bundle must register")
	assert.Equal(t, "2.0.0", defBeta.Version)
	require.NotNil(t, defBeta.Schema)
	require.Len(t, defBeta.Schema.InstanceFields, 1)
	assert.Equal(t, "beta_key", defBeta.Schema.InstanceFields[0].Key, "each adapter keeps its own schema")

	states, err := ListPluginPermissionStates(dir)
	require.NoError(t, err)
	stAlpha, ok := findPermissionState(states, alpha)
	require.True(t, ok)
	assert.Equal(t, PluginPermissionStatusPending, stAlpha.Status)
	assert.Contains(t, stAlpha.Missing, "network")
	assert.Equal(t, "adapter", stAlpha.Kind)
	assert.Equal(t, bundlePath, stAlpha.Path, "permission state points at the bundle library path")
	stBeta, ok := findPermissionState(states, beta)
	require.True(t, ok)
	assert.Equal(t, PluginPermissionStatusGranted, stBeta.Status)
	assert.Equal(t, bundlePath, stBeta.Path)

	// ValidateConfig and Start route to bundle.dispatch for beta only.
	require.NoError(t, defBeta.ValidateConfig(map[string]any{}))
	adapter, err := defBeta.Create(core.AdapterCreateContext{
		Config: map[string]any{"poll": false},
		Logger: discardLogger(),
	})
	require.NoError(t, err)
	bus := core.NewEventBus(discardLogger())
	var connected []*core.Bot
	actx := core.NewAdapterContext(beta, bus, core.NewCapabilityRegistry(), &core.RuntimeHooks{
		Logger:         discardLogger(),
		OnBotConnected: func(b *core.Bot) { connected = append(connected, b) },
	})
	require.NoError(t, adapter.Start(actx))
	assert.Len(t, connected, 1)
	require.NoError(t, adapter.Stop("test"))

	mu.Lock()
	assert.Contains(t, records, beta+":adapter.validate")
	assert.Contains(t, records, beta+":adapter.start")
	assert.NotContains(t, records, alpha+":adapter.start")
	mu.Unlock()

	assert.Equal(t, int32(1), atomic.LoadInt32(&loadCount))

	// Grant alpha's sensitive permission and rescan: the cached bundle root is
	// reused (no second library load/init), alpha becomes available while beta
	// keeps its existing registration.
	require.NoError(t, GrantPluginPermissions(dir, alpha, []string{"network"}, "admin"))
	require.NoError(t, r.ReloadExternalPlugins())
	assert.Equal(t, int32(1), atomic.LoadInt32(&loadCount), "rescan must reuse the already-loaded bundle library")

	defAlpha, alphaExists := core.GetAdapterDefinition(alpha)
	require.True(t, alphaExists, "approved bundle adapter should register on rescan")
	assert.Equal(t, "1.2.3", defAlpha.Version)
	require.NotNil(t, defAlpha.Schema)
	require.Len(t, defAlpha.Schema.InstanceFields, 1)
	assert.Equal(t, "alpha_key", defAlpha.Schema.InstanceFields[0].Key)
	defBetaAfter, betaExists := core.GetAdapterDefinition(beta)
	require.True(t, betaExists)
	assert.Equal(t, defBeta.Version, defBetaAfter.Version)

	states, err = ListPluginPermissionStates(dir)
	require.NoError(t, err)
	stAlpha, ok = findPermissionState(states, alpha)
	require.True(t, ok)
	assert.Equal(t, PluginPermissionStatusGranted, stAlpha.Status)
	assert.Empty(t, stAlpha.Missing)

	// Both adapters route through their own adapter identity.
	adAlpha, err := defAlpha.Create(core.AdapterCreateContext{Config: map[string]any{"poll": false}, Logger: discardLogger()})
	require.NoError(t, err)
	actxAlpha := core.NewAdapterContext(alpha, core.NewEventBus(discardLogger()), core.NewCapabilityRegistry(), &core.RuntimeHooks{
		Logger:         discardLogger(),
		OnBotConnected: func(b *core.Bot) {},
	})
	require.NoError(t, adAlpha.Start(actxAlpha))
	require.NoError(t, adAlpha.Stop("test"))
	mu.Lock()
	assert.Contains(t, records, alpha+":adapter.start")
	mu.Unlock()

	// Runtime stop hooks release every derived adapter; the last one unloads
	// the shared bundle parent exactly once.
	r.runStopHooks()
	assert.Equal(t, int32(1), atomic.LoadInt32(&rootShutdowns), "bundle parent should unload once after all adapters release")
}

func TestScanBundleDisabledAdapterDoesNotUnloadSiblings(t *testing.T) {
	dir := t.TempDir()
	extDir := filepath.Join(dir, "plugins_ext")
	require.NoError(t, os.MkdirAll(extDir, 0o755))
	bundlePath := filepath.Join(extDir, "bundle2.dll")
	require.NoError(t, os.WriteFile(bundlePath, []byte("fake dll"), 0o644))

	disabledName := uniqueAdapterName("bundleoff")
	enabledName := uniqueAdapterName("bundleon")
	reg := `{"name":"wzai-adapters-2","kind":"bundle","version":"1.0.0","adapters":[
		{"name":"` + disabledName + `","permissions":["events","adapter"]},
		{"name":"` + enabledName + `","permissions":["events","adapter"]}
	]}`

	var mu sync.Mutex
	var records []string
	var rootShutdowns int32
	oldLoader := loadExternalPluginHandle
	loadExternalPluginHandle = func(host *pluginhost.Host, path string) (*pluginhost.Handle, error) {
		return pluginhost.NewInMemory(makeBundleInMemoryPlugin(reg, &mu, &records, &rootShutdowns)), nil
	}
	t.Cleanup(func() { loadExternalPluginHandle = oldLoader })

	r := &Runtime{
		cwd: dir,
		cfg: &core.Config{
			ExternalDir: extDir,
			External: map[string]core.ExternalPluginConfig{
				disabledName: {Enabled: false},
			},
		},
		logger: discardLogger(),
	}
	r.scanExternalPlugins()

	_, disabledExists := core.GetAdapterDefinition(disabledName)
	assert.False(t, disabledExists)
	_, enabledExists := core.GetAdapterDefinition(enabledName)
	require.True(t, enabledExists, "disabling one bundle adapter must not disable sibling adapters")

	states, err := ListPluginPermissionStates(dir)
	require.NoError(t, err)
	st, ok := findPermissionState(states, disabledName)
	require.True(t, ok)
	assert.Equal(t, PluginPermissionStatusDisabled, st.Status)
	st, ok = findPermissionState(states, enabledName)
	require.True(t, ok)
	assert.Equal(t, PluginPermissionStatusGranted, st.Status)

	// Disabled adapter's derived handle was released (adapter shutdown
	// dispatched) and root remained alive for the enabled sibling.
	mu.Lock()
	assert.Contains(t, records, disabledName+":plugin.shutdown")
	assert.Equal(t, int32(0), atomic.LoadInt32(&rootShutdowns))
	mu.Unlock()

	r.runStopHooks()
	assert.Equal(t, int32(1), atomic.LoadInt32(&rootShutdowns))
}
