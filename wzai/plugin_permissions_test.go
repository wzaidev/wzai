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

func findPermissionState(states []PluginPermissionState, name string) (PluginPermissionState, bool) {
	for _, s := range states {
		if s.Name == name {
			return s, true
		}
	}
	return PluginPermissionState{}, false
}

func TestPluginPermissionStoreGrantRevokeAndAudit(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, GrantPluginPermissions(dir, "demo", []string{"terminal", "network"}, "admin"))
	require.NoError(t, GrantPluginPermissions(dir, "demo", []string{"network", "filesystem"}, "admin2"))

	ok, err := CheckPluginPermission(dir, "demo", pluginabi.PermissionTerminal)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = CheckPluginPermission(dir, "demo", pluginabi.PermissionFilesystem)
	require.NoError(t, err)
	assert.True(t, ok)
	// Basic permissions are always allowed.
	ok, err = CheckPluginPermission(dir, "demo", pluginabi.PermissionEvents)
	require.NoError(t, err)
	assert.True(t, ok)

	raw, err := os.ReadFile(filepath.Join(dir, "data", "plugin_permissions.json"))
	require.NoError(t, err)
	var stored PluginPermissionsFile
	require.NoError(t, json.Unmarshal(raw, &stored), "permission file must be valid JSON")
	rec := stored.Plugins["demo"]
	assert.ElementsMatch(t, []string{"terminal", "network", "filesystem"}, rec.Permissions)
	assert.Equal(t, "admin2", rec.ApprovedBy)
	assert.NotEmpty(t, rec.ApprovedAt)
	assert.NotEmpty(t, rec.UpdatedAt)
	assert.GreaterOrEqual(t, len(rec.History), 2, "grant audit history should be retained")

	require.NoError(t, RevokePluginPermissions(dir, "demo", []string{"terminal"}, "bob"))
	ok, err = CheckPluginPermission(dir, "demo", pluginabi.PermissionTerminal)
	require.NoError(t, err)
	assert.False(t, ok)
	ok, _ = CheckPluginPermission(dir, "demo", pluginabi.PermissionNetwork)
	assert.True(t, ok)

	require.NoError(t, RevokePluginPermissions(dir, "demo", nil, "bob"))
	ok, _ = CheckPluginPermission(dir, "demo", pluginabi.PermissionNetwork)
	assert.False(t, ok)

	states, err := ListPluginPermissionStates(dir)
	require.NoError(t, err)
	st, found := findPermissionState(states, "demo")
	require.True(t, found)
	assert.Equal(t, PluginPermissionStatusDenied, st.Status)

	// Unknown permissions are rejected.
	require.Error(t, GrantPluginPermissions(dir, "demo", []string{"root"}, "admin"))
}

func TestPluginPermissionStoreConcurrentGrants(t *testing.T) {
	dir := t.TempDir()
	perms := []string{"events", "send_message", "terminal", "network", "filesystem", "config", "service", "adapter"}
	var wg sync.WaitGroup
	for _, p := range perms {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			assert.NoError(t, GrantPluginPermissions(dir, "concurrent", []string{p}, "admin"))
		}(p)
	}
	wg.Wait()
	for _, p := range []string{"terminal", "network", "filesystem"} {
		ok, err := CheckPluginPermission(dir, "concurrent", p)
		require.NoError(t, err)
		assert.True(t, ok, "permission %s should be persisted after concurrent grants", p)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "data", "plugin_permissions.json"))
	require.NoError(t, err)
	var stored PluginPermissionsFile
	require.NoError(t, json.Unmarshal(raw, &stored))
	assert.Equal(t, pluginPermissionsVersion, stored.Version)
}

func TestPluginPermissionStoreCorruptFailsClosed(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data", "plugin_permissions.json"), []byte("{not-json"), 0o644))

	ok, err := CheckPluginPermission(dir, "demo", pluginabi.PermissionTerminal)
	require.Error(t, err, "corrupt permission file must surface an error")
	assert.False(t, ok, "corrupt permission file must fail closed")

	require.Error(t, GrantPluginPermissions(dir, "demo", []string{"terminal"}, "admin"),
		"grant must not silently overwrite a corrupt audit file")

	outcome := evaluatePluginPermissions(dir, "demo", []string{"events", "terminal"})
	assert.Equal(t, PluginPermissionStatusDenied, outcome.Status)
	assert.Equal(t, []string{"terminal"}, outcome.Missing)
	assert.NotNil(t, outcome.StoreError)

	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()

	var setupCalls atomic.Int32
	imp := &pluginhost.InMemoryPlugin{
		Info: pluginhost.PluginInfo{Name: "corrupt_sensitive", Version: "1", Permissions: []string{"events", "terminal"}},
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			if method == pluginabi.MethodPluginSetup {
				setupCalls.Add(1)
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := pluginhost.NewInMemory(imp)
	p := rt.wrapExternalPlugin(imp.Info, h)
	require.Error(t, rt.LoadPluginForTest(p), "sensitive plugin must be blocked when store is corrupt")
	assert.Zero(t, setupCalls.Load(), "blocked plugin.setup must not be called")
	assert.True(t, h.Closed(), "blocked handle should be released")

	states, listErr := ListPluginPermissionStates(dir)
	require.Error(t, listErr)
	st, found := findPermissionState(states, "corrupt_sensitive")
	require.True(t, found)
	assert.Equal(t, PluginPermissionStatusDenied, st.Status)
	assert.Contains(t, st.Missing, "terminal")
}

func TestPluginSensitivePermissionPendingThenGranted(t *testing.T) {
	dir := t.TempDir()
	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()

	var setupCalls, shutdownCalls atomic.Int32
	newImp := func(name string) *pluginhost.InMemoryPlugin {
		return &pluginhost.InMemoryPlugin{
			Info: pluginhost.PluginInfo{
				Name: name, Version: "1",
				Permissions: []string{"events", "send_message", "network"},
			},
			Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
				switch method {
				case pluginabi.MethodPluginSetup:
					setupCalls.Add(1)
				case pluginabi.MethodPluginShutdown:
					shutdownCalls.Add(1)
				}
				return json.RawMessage(`{"ok":true}`), nil
			},
		}
	}

	imp := newImp("net_plugin")
	h := pluginhost.NewInMemory(imp)
	p := rt.wrapExternalPlugin(imp.Info, h)
	err = rt.LoadPluginForTest(p)
	require.Error(t, err, "plugin declaring network without grant must not load")
	assert.Contains(t, err.Error(), "permission blocked")
	assert.Zero(t, setupCalls.Load(), "blocked plugin.setup must not be called")

	states, err := ListPluginPermissionStates(dir)
	require.NoError(t, err)
	st, found := findPermissionState(states, "net_plugin")
	require.True(t, found)
	assert.Equal(t, PluginPermissionStatusPending, st.Status)
	assert.Contains(t, st.Missing, "network")
	assert.Contains(t, st.Declared, "events")

	// Grant the sensitive permission; a fresh wrapped plugin now loads.
	require.NoError(t, GrantPluginPermissions(dir, "net_plugin", []string{"network"}, "admin"))
	states, err = ListPluginPermissionStates(dir)
	require.NoError(t, err)
	st, _ = findPermissionState(states, "net_plugin")
	assert.Equal(t, PluginPermissionStatusGranted, st.Status)
	assert.Empty(t, st.Missing)
	assert.Equal(t, "admin", st.ApprovedBy)
	assert.NotEmpty(t, st.ApprovedAt)

	imp2 := newImp("net_plugin")
	h2 := pluginhost.NewInMemory(imp2)
	p2 := rt.wrapExternalPlugin(imp2.Info, h2)
	require.NoError(t, rt.LoadPluginForTest(p2))
	assert.Equal(t, int32(1), setupCalls.Load(), "approved plugin.setup should run")
	assert.True(t, h2.HasPermission(pluginabi.PermissionNetwork))
	assert.False(t, h2.HasPermission(pluginabi.PermissionTerminal))

	// A wrapper created before approval also re-checks at setup time.
	require.NoError(t, GrantPluginPermissions(dir, "net_plugin_late", []string{"network"}, "admin"))
	impLate := &pluginhost.InMemoryPlugin{
		Info: pluginhost.PluginInfo{Name: "net_plugin_late", Version: "1", Permissions: []string{"network"}},
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			if method == pluginabi.MethodPluginSetup {
				setupCalls.Add(1)
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	hLate := pluginhost.NewInMemory(impLate)
	pLate := rt.wrapExternalPlugin(impLate.Info, hLate)
	require.NoError(t, rt.LoadPluginForTest(pLate))
}

func TestLegacyPluginWithoutPermissionsRunsButSensitiveDenied(t *testing.T) {
	dir := t.TempDir()
	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()

	var setupCalls atomic.Int32
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			if method == pluginabi.MethodPluginSetup {
				setupCalls.Add(1)
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := pluginhost.NewInMemory(imp)
	// No Info and no Permissions: legacy plugin declaration (empty).
	p := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: "legacy_plugin", Version: "1"}, h)
	require.NoError(t, rt.LoadPluginForTest(p))
	assert.Equal(t, int32(1), setupCalls.Load(), "legacy plugin without permissions must keep working")
	assert.False(t, h.HasPermission(pluginabi.PermissionTerminal))
	assert.False(t, h.HasPermission(pluginabi.PermissionNetwork))
	assert.False(t, h.HasPermission(pluginabi.PermissionFilesystem))
	assert.True(t, h.HasPermission(pluginabi.PermissionEvents))

	// Sensitive host API is still denied through host.call for legacy plugins.
	req, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot:    h.HostSlot(),
		ID:      "h1",
		Method:  pluginabi.MethodHostWriteFile,
		Payload: json.RawMessage(`{"path":"legacy.txt","content":"x"}`),
	})
	res, err := h.CallPlugin(pluginabi.MethodHostCall, req)
	require.NoError(t, err)
	var resp pluginabi.RPCResponse
	require.NoError(t, json.Unmarshal([]byte(res), &resp))
	assert.Contains(t, resp.Error, "permission denied: filesystem")

	states, err := ListPluginPermissionStates(dir)
	require.NoError(t, err)
	st, found := findPermissionState(states, "legacy_plugin")
	require.True(t, found)
	assert.Equal(t, PluginPermissionStatusGranted, st.Status)
}

func TestExternalAdapterPermissionPendingThenGranted(t *testing.T) {
	dir := t.TempDir()
	name := uniqueAdapterName("extperm")
	var startCalls atomic.Int32
	imp := &pluginhost.InMemoryPlugin{
		Info: pluginhost.PluginInfo{
			Name: name, Version: "1", Kind: "adapter",
			Permissions: []string{"adapter", "network"},
		},
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				startCalls.Add(1)
				return json.RawMessage(`{"result":"ok","host":[{"id":"e1","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"bot-1"}}]}`), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"result":"ok"}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := pluginhost.NewInMemory(imp)
	defer h.Unload()
	r := &Runtime{cwd: dir, logger: discardLogger()}
	r.registerExternalAdapter(imp.Info, h)

	def, ok := core.GetAdapterDefinition(name)
	require.True(t, ok, "pending adapter definition should be registered but start-blocked")
	actx := core.NewAdapterContext(name, core.NewEventBus(discardLogger()), core.NewCapabilityRegistry(), &core.RuntimeHooks{Logger: discardLogger()})

	ad, err := def.Create(core.AdapterCreateContext{Config: map[string]any{}, Logger: discardLogger()})
	require.NoError(t, err)
	err = ad.Start(actx)
	require.Error(t, err, "adapter declaring network without grant must not start")
	assert.Contains(t, err.Error(), "permission blocked")
	assert.Zero(t, startCalls.Load(), "adapter.start RPC must not be called while pending")

	states, err := ListPluginPermissionStates(dir)
	require.NoError(t, err)
	st, found := findPermissionState(states, name)
	require.True(t, found)
	assert.Equal(t, PluginPermissionStatusPending, st.Status)
	assert.Contains(t, st.Missing, "network")

	require.NoError(t, GrantPluginPermissions(dir, name, []string{"network"}, "admin"))
	err = ad.Start(actx)
	require.NoError(t, err, "approved adapter should start")
	assert.Equal(t, int32(1), startCalls.Load())
	states, err = ListPluginPermissionStates(dir)
	require.NoError(t, err)
	st, _ = findPermissionState(states, name)
	assert.Equal(t, PluginPermissionStatusGranted, st.Status)
}

func TestReloadExternalPluginPathLookupIsExact(t *testing.T) {
	dir := t.TempDir()
	ext := pluginFileExt()
	// echo2 and echo_c must not be mistaken for plugin "echo".
	require.NoError(t, os.WriteFile(filepath.Join(dir, "echo2"+ext), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "echo_c"+ext), []byte("x"), 0o644))
	_, found := lookupExternalPluginPath(dir, "echo", dir, ext)
	assert.False(t, found, "reload must not glob-match echo2/echo_c")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "echo"+ext), []byte("x"), 0o644))
	path, found := lookupExternalPluginPath(dir, "echo", dir, ext)
	require.True(t, found)
	assert.Equal(t, filepath.Join(dir, "echo"+ext), path)

	// Recorded exact path takes precedence even if plugin name differs from
	// the library filename.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "renamed"+ext), []byte("x"), 0o644))
	rememberExternalPluginPath(dir, "custom_name", filepath.Join(dir, "renamed"+ext))
	path, found = lookupExternalPluginPath(dir, "custom_name", dir, ext)
	require.True(t, found)
	assert.Equal(t, filepath.Join(dir, "renamed"+ext), path)
}

func TestDisabledPluginBlockedAtWrapSetup(t *testing.T) {
	dir := t.TempDir()
	yamlCfg := "prefix: \".\"\nexternal:\n  disabled_plugin:\n    enabled: false\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(yamlCfg), 0o644))
	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()
	var setupCalls atomic.Int32
	h := pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			if method == pluginabi.MethodPluginSetup {
				setupCalls.Add(1)
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	})
	p := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: "disabled_plugin", Version: "1"}, h)
	err = rt.LoadPluginForTest(p)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disabled")
	assert.Zero(t, setupCalls.Load())
	states, err := ListPluginPermissionStates(dir)
	require.NoError(t, err)
	st, found := findPermissionState(states, "disabled_plugin")
	require.True(t, found)
	assert.Equal(t, PluginPermissionStatusDisabled, st.Status)
}
