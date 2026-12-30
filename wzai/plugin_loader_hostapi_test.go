package wzai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
	servicescreenshot "github.com/wzai/wzai/service/screenshot"
)

type fakeScreenshotBackend struct {
	data []byte
	err  error
	got  servicescreenshot.CaptureRequest
}

func (b *fakeScreenshotBackend) Capture(_ context.Context, req servicescreenshot.CaptureRequest) ([]byte, error) {
	b.got = req
	if b.err != nil {
		return nil, b.err
	}
	return b.data, nil
}

func TestHostScreenshotReturnsBase64AndRemovesTempFile(t *testing.T) {
	dir := t.TempDir()
	svc := servicescreenshot.New(dir)
	img := []byte("\x89PNG\r\n\x1a\nfake-png-data")
	backend := &fakeScreenshotBackend{data: img}
	svc.SetBackend(backend)
	r := &Runtime{services: map[string]any{"screenshot": svc}, logger: discardLogger()}

	payload, _ := json.Marshal(map[string]any{
		"html":            "<html><body>hi</body></html>",
		"width":           640,
		"height":          480,
		"full_page":       true,
		"type":            "png",
		"quality":         80,
		"wait_until":      "networkidle",
		"timeout_seconds": 5,
	})
	resp := r.hostScreenshot(pluginabi.RPCRequest{ID: "shot1", Payload: payload})
	require.Empty(t, resp.Error)
	require.Equal(t, "shot1", resp.ID)

	var out struct {
		Data string `json:"data"`
		Mime string `json:"mime"`
		Size int    `json:"size"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &out))
	assert.Equal(t, "image/png", out.Mime)
	assert.Equal(t, len(img), out.Size)
	decoded, err := base64.StdEncoding.DecodeString(out.Data)
	require.NoError(t, err)
	assert.Equal(t, img, decoded)
	assert.Equal(t, 640, backend.got.Width)
	assert.Equal(t, 480, backend.got.Height)
	assert.True(t, backend.got.FullPage)
	assert.Equal(t, "networkidle", backend.got.WaitUntil)
	assert.NotContains(t, string(resp.Result), dir, "result must not expose the local temp path")

	entries, err := os.ReadDir(svc.Dir())
	require.NoError(t, err)
	assert.Empty(t, entries, "successful screenshot temp file must be removed")

	// JPEG requests report image/jpeg.
	backend.data = []byte("jpeg-bytes")
	jpegPayload, _ := json.Marshal(map[string]any{"html": "<p>x</p>", "type": "jpeg", "quality": 70})
	resp = r.hostScreenshot(pluginabi.RPCRequest{ID: "shot2", Payload: jpegPayload})
	require.Empty(t, resp.Error)
	var jpegOut struct {
		Mime string `json:"mime"`
		Size int    `json:"size"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &jpegOut))
	assert.Equal(t, "image/jpeg", jpegOut.Mime)
	assert.Equal(t, len("jpeg-bytes"), jpegOut.Size)
}

func TestHostScreenshotValidationAndUnavailable(t *testing.T) {
	r := &Runtime{services: map[string]any{}, logger: discardLogger()}

	resp := r.hostScreenshot(pluginabi.RPCRequest{ID: "e1", Payload: json.RawMessage(`{"html":""}`)})
	assert.Equal(t, "e1", resp.ID)
	assert.Contains(t, resp.Error, "html is required")

	resp = r.hostScreenshot(pluginabi.RPCRequest{ID: "e2", Payload: json.RawMessage(`{`)})
	assert.Contains(t, resp.Error, "invalid payload")

	big := strings.Repeat("a", (2<<20)+1)
	payload, _ := json.Marshal(map[string]any{"html": big})
	resp = r.hostScreenshot(pluginabi.RPCRequest{ID: "e3", Payload: payload})
	assert.Contains(t, resp.Error, "exceeds")

	resp = r.hostScreenshot(pluginabi.RPCRequest{ID: "e4", Payload: json.RawMessage(`{"html":"<p>x</p>"}`)})
	assert.Equal(t, "screenshot service unavailable", resp.Error)

	// Wrong service type is also unavailable.
	r.services["screenshot"] = "not-a-service"
	resp = r.hostScreenshot(pluginabi.RPCRequest{ID: "e5", Payload: json.RawMessage(`{"html":"<p>x</p>"}`)})
	assert.Equal(t, "screenshot service unavailable", resp.Error)

	// Backend errors are returned (truncated) without leaking the temp path.
	svc := servicescreenshot.New(t.TempDir())
	svc.SetBackend(&fakeScreenshotBackend{err: errors.New("chrome exploded")})
	r.services["screenshot"] = svc
	resp = r.hostScreenshot(pluginabi.RPCRequest{ID: "e6", Payload: json.RawMessage(`{"html":"<p>x</p>"}`)})
	assert.Contains(t, resp.Error, "chrome exploded")
	assert.NotContains(t, resp.Error, svc.Dir())
}

func TestHostAPIInvokesBotAction(t *testing.T) {
	var gotAction string
	var gotParams map[string]any
	bot := &core.Bot{
		ID:       "b1",
		Adapter:  "fake",
		Nickname: "FakeBot",
		Online:   true,
		SendAPI: func(action string, params map[string]any, out any) error {
			gotAction = action
			gotParams = params
			if action == "fail" {
				return errors.New("adapter says no")
			}
			if p, ok := out.(*any); ok {
				*p = map[string]any{"status": "ok", "n": 3}
			}
			return nil
		},
	}
	r := &Runtime{
		bots:     map[string]*core.Bot{"fake:b1": bot},
		services: map[string]any{},
		logger:   discardLogger(),
	}

	payload := json.RawMessage(`{"adapter":"fake","bot_id":"b1","action":"set_group_ban","params":{"group_id":1,"user_id":2}}`)
	resp := r.hostAPI(pluginabi.RPCRequest{ID: "api1", Payload: payload})
	require.Empty(t, resp.Error)
	assert.Equal(t, "api1", resp.ID)
	assert.JSONEq(t, `{"status":"ok","n":3}`, string(resp.Result))
	assert.Equal(t, "set_group_ban", gotAction)
	assert.Equal(t, float64(1), gotParams["group_id"])
	assert.Equal(t, float64(2), gotParams["user_id"])

	// Nil params defaults to an empty map.
	gotParams = nil
	resp = r.hostAPI(pluginabi.RPCRequest{ID: "api2", Payload: json.RawMessage(`{"adapter":"fake","action":"ping"}`)})
	require.Empty(t, resp.Error)
	assert.NotNil(t, gotParams)
	assert.Empty(t, gotParams)

	// Adapter error propagates as an RPC error string.
	resp = r.hostAPI(pluginabi.RPCRequest{ID: "api3", Payload: json.RawMessage(`{"action":"fail"}`)})
	require.Equal(t, "api3", resp.ID)
	assert.Contains(t, resp.Error, "adapter says no")
	assert.Empty(t, resp.Result)

	// Missing action / bot / callback are rejected.
	resp = r.hostAPI(pluginabi.RPCRequest{ID: "api4", Payload: json.RawMessage(`{"action":""}`)})
	assert.Contains(t, resp.Error, "action is required")
	resp = r.hostAPI(pluginabi.RPCRequest{ID: "api5", Payload: json.RawMessage(`{"adapter":"missing","action":"x"}`)})
	assert.Equal(t, "bot not found", resp.Error)
	r.bots["fake:nosend"] = &core.Bot{ID: "nosend", Adapter: "fake"}
	resp = r.hostAPI(pluginabi.RPCRequest{ID: "api6", Payload: json.RawMessage(`{"adapter":"fake","bot_id":"nosend","action":"x"}`)})
	assert.Contains(t, resp.Error, "SendAPI")

	// Successful call with no out data yields null.
	bot.SendAPI = func(action string, params map[string]any, out any) error { return nil }
	resp = r.hostAPI(pluginabi.RPCRequest{ID: "api7", Payload: json.RawMessage(`{"adapter":"fake","bot_id":"b1","action":"noop"}`)})
	require.Empty(t, resp.Error)
	assert.Equal(t, "null", string(resp.Result))
}

func TestHostRuntimeInfoSnapshot(t *testing.T) {
	r := &Runtime{
		cfg: &core.Config{
			Owners: []any{"10001"},
			Admins: []any{float64(20002)},
		},
		bots: map[string]*core.Bot{
			"onebotv11:123": {ID: "123", Adapter: "onebotv11", Nickname: "Bot", Online: true},
		},
		plugins: map[string]*pluginEntry{
			"builtin_p": {plugin: Plugin{Name: "builtin_p", Version: "1.0.0", Priority: 100}, builtin: true},
			"ext_p":     {plugin: Plugin{Name: "ext_p", Version: "2.0.0", Priority: 5}, builtin: false},
		},
		logger: discardLogger(),
	}
	resp := r.hostRuntimeInfo(pluginabi.RPCRequest{ID: "info1"})
	require.Empty(t, resp.Error)

	var info struct {
		Version         string  `json:"version"`
		UptimeSeconds   float64 `json:"uptime_seconds"`
		StartedAt       int64   `json:"started_at"`
		Bots            []map[string]any
		Plugins         []map[string]any `json:"plugins"`
		PluginCount     int              `json:"plugin_count"`
		ExternalPlugins int              `json:"external_plugins"`
		Adapters        []string         `json:"adapters"`
		Owners          []any            `json:"owners"`
		Admins          []any            `json:"admins"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &info))
	assert.Equal(t, "wzai", info.Version)
	assert.GreaterOrEqual(t, info.UptimeSeconds, 0.0)
	assert.Greater(t, info.StartedAt, int64(0))
	require.Len(t, info.Bots, 1)
	assert.Equal(t, "123", info.Bots[0]["bot_id"])
	assert.Equal(t, "onebotv11", info.Bots[0]["adapter"])
	assert.Equal(t, "Bot", info.Bots[0]["nickname"])
	assert.Equal(t, true, info.Bots[0]["online"])
	assert.Equal(t, 2, info.PluginCount)
	assert.Equal(t, 1, info.ExternalPlugins)
	require.Len(t, info.Plugins, 2)
	var extPriority float64
	for _, p := range info.Plugins {
		if p["name"] == "ext_p" {
			extPriority = p["priority"].(float64)
			assert.Equal(t, true, p["external"])
		}
	}
	assert.Equal(t, float64(5), extPriority)
	assert.NotNil(t, info.Adapters)
	require.Len(t, info.Owners, 1)
	require.Len(t, info.Admins, 1)
}

func TestExternalPluginHostMethodsAreReachableWithoutSensitivePermissions(t *testing.T) {
	dir := t.TempDir()
	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()

	h := pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":"ok"}`), nil
		},
	})
	p := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: "host_methods_basic", Version: "1"}, h)
	require.Equal(t, 100, p.Priority)
	require.NoError(t, rt.LoadPluginForTest(p)) // setup + handler installed

	// host.runtimeInfo is a basic non-sensitive method and must work even with
	// no granted permissions. Use the host.call fallback path to reach onCall.
	reqPayload, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot:   h.HostSlot(),
		ID:     "ri-1",
		Method: pluginabi.MethodHostRuntimeInfo,
	})
	res, err := h.CallPlugin(pluginabi.MethodHostCall, reqPayload)
	require.NoError(t, err)
	var resp pluginabi.RPCResponse
	require.NoError(t, json.Unmarshal(res, &resp))
	require.Empty(t, resp.Error)
	require.Equal(t, "ri-1", resp.ID)
	var info map[string]any
	require.NoError(t, json.Unmarshal(resp.Result, &info))
	assert.Equal(t, "wzai", info["version"])
	assert.NotNil(t, info["plugins"])

	// host.screenshot with no screenshot service returns a structured error
	// (not a permission denial).
	shotReq, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot:    h.HostSlot(),
		ID:      "shot-1",
		Method:  pluginabi.MethodHostScreenshot,
		Payload: json.RawMessage(`{"html":"<p>x</p>"}`),
	})
	res, err = h.CallPlugin(pluginabi.MethodHostCall, shotReq)
	require.NoError(t, err)
	resp = pluginabi.RPCResponse{}
	require.NoError(t, json.Unmarshal(res, &resp))
	assert.NotContains(t, resp.Error, "permission denied")
	assert.NotEmpty(t, resp.Error)
}
