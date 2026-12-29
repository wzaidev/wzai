package pluginhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/pluginabi"
)

func bundleRegisterJSON(adapters ...map[string]any) string {
	info := map[string]any{
		"name":        "test-bundle",
		"kind":        "bundle",
		"version":     "1.0.0",
		"description": "bundle test",
		"adapters":    adapters,
	}
	raw, _ := json.Marshal(info)
	return string(raw)
}

func adapterDecl(name string, perms []string, schema map[string]any) map[string]any {
	m := map[string]any{
		"name":        name,
		"version":     "1.0.0",
		"description": name + " adapter",
		"permissions": perms,
	}
	if schema != nil {
		m["schema"] = schema
	}
	return m
}

func newRegisteredBundleHandle(t *testing.T, imp *InMemoryPlugin) (*Handle, PluginInfo) {
	t.Helper()
	h := NewInMemory(imp)
	info, err := h.Register()
	require.NoError(t, err)
	t.Cleanup(h.Unload)
	return h, info
}

func TestBundleRegisterValidation(t *testing.T) {
	validAdapters := []map[string]any{
		adapterDecl("alpha", []string{"events", "adapter"}, map[string]any{"type": "object"}),
		adapterDecl("beta", []string{"events", "network"}, map[string]any{"type": "object"}),
	}
	validJSON := bundleRegisterJSON(validAdapters...)
	h, info := newRegisteredBundleHandle(t, &InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			if method == pluginabi.MethodPluginRegister {
				return json.RawMessage(validJSON), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	})
	assert.True(t, h.IsBundle())
	assert.Equal(t, KindBundle, info.Kind)
	require.Len(t, info.Adapters, 2)
	assert.Equal(t, "alpha", info.Adapters[0].Name)
	assert.Equal(t, []string{"events", "adapter"}, info.Adapters[0].Permissions)
	assert.JSONEq(t, `{"type":"object"}`, string(info.Adapters[0].Schema))
	adapters := h.BundleAdapters()
	require.Len(t, adapters, 2)
	assert.Equal(t, "beta", adapters[1].Name)
	adapters[0].Permissions[0] = "mutated"
	assert.Equal(t, []string{"events", "adapter"}, h.BundleAdapters()[0].Permissions, "BundleAdapters must return a copy")

	// Deriving requires a declared adapter and rejects duplicate active derives.
	assert.Nil(t, h.DeriveAdapter(BundleAdapterInfo{Name: "missing"}))
	assert.Nil(t, h.DeriveAdapter(BundleAdapterInfo{Name: ""}))
	dAlpha := h.DeriveAdapter(h.BundleAdapters()[0])
	require.NotNil(t, dAlpha)
	assert.Nil(t, h.DeriveAdapter(h.BundleAdapters()[0]), "duplicate active derive must be rejected")
	assert.True(t, dAlpha.Path() == h.Path())

	invalidCases := []struct {
		name string
		resp string
	}{
		{"empty adapter name", bundleRegisterJSON(adapterDecl("", nil, nil))},
		{"duplicate adapter names", bundleRegisterJSON(adapterDecl("dup", nil, nil), adapterDecl("dup", nil, nil))},
		{"whitespace in name", bundleRegisterJSON(adapterDecl("bad name", nil, nil))},
		{"path separator in name", bundleRegisterJSON(adapterDecl("bad/name", nil, nil))},
		{"bundle without adapters", bundleRegisterJSON()},
		{"adapters on non-bundle kind", `{"name":"x","kind":"adapter","adapters":[{"name":"a"}]}`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewInMemory(&InMemoryPlugin{
				Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
					if method == pluginabi.MethodPluginRegister {
						return json.RawMessage(tc.resp), nil
					}
					return json.RawMessage(`{"ok":true}`), nil
				},
			})
			defer h.Unload()
			var info PluginInfo
			var err error
			require.NotPanics(t, func() {
				info, err = h.Register()
			})
			require.Error(t, err)
			assert.False(t, h.IsBundle())
			assert.Empty(t, info.Adapters, "invalid register response should not be accepted")
		})
	}
}

func TestBundleDerivedRoutingHostCallsPermissionsAndShutdown(t *testing.T) {
	var mu sync.Mutex
	var dispatches []string
	var lastPayload string
	rootShutdowns := 0
	var viaHostCall string
	var parent *Handle

	alphaSchema := `{"type":"object","properties":{"token":{"type":"string"}}}`
	betaSchema := `{"type":"object","properties":{"instances":{"type":"array"}}}`
	reg := bundleRegisterJSON(
		map[string]any{
			"name": "alpha", "version": "1.2.3", "description": "Alpha adapter",
			"permissions": []string{"events", "adapter", "network", "filesystem"},
			"schema":      json.RawMessage(alphaSchema),
		},
		map[string]any{
			"name": "beta", "version": "2.0.0", "description": "Beta adapter",
			"permissions": []string{"events", "adapter", "network", "filesystem"},
			"schema":      json.RawMessage(betaSchema),
		},
	)

	imp := &InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodPluginRegister:
				return json.RawMessage(reg), nil
			case pluginabi.MethodPluginShutdown:
				mu.Lock()
				rootShutdowns++
				mu.Unlock()
				return json.RawMessage(`{"result":"root-stopped"}`), nil
			case pluginabi.MethodBundleDispatch:
				var d struct {
					Adapter string `json:"adapter"`
					Method  string `json:"method"`
					Payload string `json:"payload"`
				}
				if err := json.Unmarshal(payload, &d); err != nil {
					return json.RawMessage(`{"error":"bad bundle payload"}`), nil
				}
				mu.Lock()
				dispatches = append(dispatches, d.Adapter+":"+d.Method)
				lastPayload = d.Payload
				mu.Unlock()
				switch d.Method {
				case pluginabi.MethodPluginSetup:
					return json.RawMessage(`{"result":"setup-` + d.Adapter + `"}`), nil
				case pluginabi.MethodPluginShutdown:
					return json.RawMessage(`{"result":"shutdown-` + d.Adapter + `"}`), nil
				case pluginabi.MethodAdapterStart:
					return json.RawMessage(`{"result":"ok","host":[{"id":"emit-` + d.Adapter + `","method":"adapter.emit","payload":{"action":"log","msg":"started ` + d.Adapter + `"}}]}`), nil
				case pluginabi.MethodAdapterSend:
					return json.RawMessage(`{"result":{"message_id":"` + d.Adapter + `-1"}}`), nil
				case pluginabi.MethodAdapterAPI:
					if d.Adapter == "alpha" {
						var q pluginabi.HostCallRequest
						_ = json.Unmarshal([]byte(d.Payload), &q)
						q.Slot = parent.HostSlot()
						q.ID = "live"
						q.Method = pluginabi.MethodHostLog
						q.Payload = json.RawMessage(`{"level":"info","msg":"inside"}`)
						raw, _ := json.Marshal(q)
						out := hostCall(parent.HostSlot(), pluginabi.MethodHostLog, string(raw))
						mu.Lock()
						viaHostCall = out
						mu.Unlock()
					}
					return json.RawMessage(`{"result":"api-ok"}`), nil
				case pluginabi.MethodAdapterPoll:
					return json.RawMessage(`{"host":[]}`), nil
				}
				return json.RawMessage(`{"result":"ok"}`), nil
			}
			return json.RawMessage(`{"error":"unknown method"}`), nil
		},
	}
	parent = NewInMemory(imp)
	info, err := parent.Register()
	require.NoError(t, err)
	require.True(t, parent.IsBundle())
	require.Len(t, info.Adapters, 2)

	alpha := parent.DeriveAdapter(info.Adapters[0])
	beta := parent.DeriveAdapter(info.Adapters[1])
	require.NotNil(t, alpha)
	require.NotNil(t, beta)
	defer alpha.Unload()
	defer beta.Unload()

	// Independent permission grants and sandbox work dirs.
	alpha.SetPermissions(info.Adapters[0].Permissions, []string{"filesystem"})
	beta.SetPermissions(info.Adapters[1].Permissions, []string{"network"})
	alphaDir := t.TempDir()
	betaDir := t.TempDir()
	alpha.ConfigureSandbox(SandboxConfig{WorkDir: alphaDir})
	beta.ConfigureSandbox(SandboxConfig{WorkDir: betaDir})
	assert.True(t, alpha.HasPermission(pluginabi.PermissionFilesystem))
	assert.False(t, alpha.HasPermission(pluginabi.PermissionNetwork))
	assert.True(t, beta.HasPermission(pluginabi.PermissionNetwork))
	assert.False(t, beta.HasPermission(pluginabi.PermissionFilesystem))
	assert.Equal(t, parent.HostSlot(), alpha.HostSlot())
	assert.Equal(t, alpha.HostSlot(), beta.HostSlot())

	var alphaHosts, betaHosts []string
	alpha.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		alphaHosts = append(alphaHosts, req.ID+":"+req.Method)
		return pluginabi.RPCResponse{ID: req.ID}
	})
	beta.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		betaHosts = append(betaHosts, req.ID+":"+req.Method)
		return pluginabi.RPCResponse{ID: req.ID}
	})

	// adapter.start is routed through bundle.dispatch with the original
	// payload string, and the response host array runs on alpha's handler.
	res, err := alpha.CallPlugin(pluginabi.MethodAdapterStart, []byte(`{"alpha":true}`))
	require.NoError(t, err)
	assert.JSONEq(t, `"ok"`, string(res))
	mu.Lock()
	assert.Equal(t, `{"alpha":true}`, lastPayload)
	mu.Unlock()
	assert.Equal(t, []string{"emit-alpha:adapter.emit"}, alphaHosts)
	assert.Empty(t, betaHosts)

	// plugin.setup on a derived handle also goes through bundle.dispatch.
	require.NoError(t, alpha.Setup(json.RawMessage(`{"greeting":"hi"}`)))
	mu.Lock()
	assert.Equal(t, `{"greeting":"hi"}`, lastPayload)
	mu.Unlock()

	// beta uses the same shared library but its own dispatch identity/handler.
	res, err = beta.CallPlugin(pluginabi.MethodAdapterSend, []byte(`{"bot_id":"b"}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"message_id":"beta-1"}`, string(res))

	// Per-adapter permission checks on host.call (filesystem allowed for
	// alpha, denied for beta; network denied for alpha).
	writeReq, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot:    alpha.HostSlot(),
		ID:      "fs-a",
		Method:  pluginabi.MethodHostWriteFile,
		Payload: json.RawMessage(`{"path":"a.txt","content":"hello"}`),
	})
	res, err = alpha.CallPlugin(pluginabi.MethodHostCall, writeReq)
	require.NoError(t, err)
	var resp pluginabi.RPCResponse
	require.NoError(t, json.Unmarshal([]byte(res), &resp))
	assert.Empty(t, resp.Error)
	content, err := os.ReadFile(filepath.Join(alphaDir, "a.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(content))

	res, err = beta.CallPlugin(pluginabi.MethodHostCall, writeReq)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(res), &resp))
	assert.Contains(t, resp.Error, "permission denied: filesystem")

	netReq, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot:    alpha.HostSlot(),
		ID:      "net-a",
		Method:  pluginabi.MethodHostHTTP,
		Payload: json.RawMessage(`{"url":"http://127.0.0.1:1/"}`),
	})
	res, err = alpha.CallPlugin(pluginabi.MethodHostCall, netReq)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(res), &resp))
	assert.Contains(t, resp.Error, "permission denied: network")

	// Synchronous C-trampoline host.call during a bundle.dispatch native call
	// must route to the active derived adapter's handler.
	alphaHosts = nil
	betaHosts = nil
	_, err = alpha.CallPlugin(pluginabi.MethodAdapterAPI, []byte(`{"action":"ping"}`))
	require.NoError(t, err)
	assert.Equal(t, []string{"live:host.log"}, alphaHosts)
	assert.Empty(t, betaHosts)
	mu.Lock()
	assert.NotEmpty(t, viaHostCall)
	mu.Unlock()

	// Shutting down alpha dispatches plugin.shutdown only for alpha and does
	// not unload the shared library (beta keeps working).
	mu.Lock()
	dispatches = nil
	mu.Unlock()
	alpha.Shutdown()
	alpha.Shutdown()
	mu.Lock()
	assert.Equal(t, []string{"alpha:plugin.shutdown"}, dispatches)
	assert.Equal(t, 0, rootShutdowns)
	mu.Unlock()
	assert.False(t, alpha.Closed())
	assert.False(t, beta.Closed())
	_, err = beta.CallPlugin(pluginabi.MethodAdapterSend, []byte(`{}`))
	require.NoError(t, err, "beta must keep working after alpha shutdown")
	mu.Lock()
	dispatches = nil
	mu.Unlock()

	// Unloading alpha must not shut down the parent while beta lives.
	alpha.Unload()
	alpha.Unload()
	mu.Lock()
	assert.Equal(t, 0, rootShutdowns)
	assert.Empty(t, dispatches, "alpha shutdown was already delivered once")
	mu.Unlock()
	assert.True(t, alpha.Closed())
	assert.False(t, parent.Closed())

	// Unloading the last derived handle unloads the parent exactly once.
	mu.Lock()
	dispatches = nil
	mu.Unlock()
	beta.Unload()
	beta.Unload()
	mu.Lock()
	assert.Equal(t, []string{"beta:plugin.shutdown"}, dispatches)
	assert.Equal(t, 1, rootShutdowns, "bundle root must be unloaded once after the last adapter")
	mu.Unlock()
	assert.True(t, beta.Closed())
	assert.True(t, parent.Closed())

	parent.Unload()
	parent.Unload()
	mu.Lock()
	assert.Equal(t, 1, rootShutdowns, "repeated parent unload must be idempotent")
	mu.Unlock()
}

func TestBundleDerivedConcurrentCallsAreSerialized(t *testing.T) {
	reg := bundleRegisterJSON(
		adapterDecl("one", []string{"events", "adapter"}, nil),
		adapterDecl("two", []string{"events", "adapter"}, nil),
	)
	var active int32
	var maxActive int32
	var calls int32
	imp := &InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodPluginRegister:
				return json.RawMessage(reg), nil
			case pluginabi.MethodBundleDispatch:
				cur := atomic.AddInt32(&active, 1)
				for {
					prev := atomic.LoadInt32(&maxActive)
					if cur <= prev || atomic.CompareAndSwapInt32(&maxActive, prev, cur) {
						break
					}
				}
				time.Sleep(3 * time.Millisecond)
				atomic.AddInt32(&active, -1)
				atomic.AddInt32(&calls, 1)
				return json.RawMessage(`{"result":"ok"}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	root, info := newRegisteredBundleHandle(t, imp)
	one := root.DeriveAdapter(info.Adapters[0])
	two := root.DeriveAdapter(info.Adapters[1])
	require.NotNil(t, one)
	require.NotNil(t, two)
	defer one.Unload()
	defer two.Unload()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 2; j++ {
				_, err := one.CallPluginRaw(pluginabi.MethodAdapterPoll, []byte(`{}`))
				assert.NoError(t, err)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 2; j++ {
				_, err := two.CallPluginRaw(pluginabi.MethodAdapterInstances, nil)
				assert.NoError(t, err)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(32), atomic.LoadInt32(&calls))
	assert.Equal(t, int32(1), atomic.LoadInt32(&maxActive), "bundle adapter native calls must not overlap")
}
