package pluginhost

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/pluginabi"
)

func TestHostCallFallbackRoutesToSlot(t *testing.T) {
	var seen []pluginabi.RPCRequest
	pluginCalls := 0
	imp := &InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			pluginCalls++
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := NewInMemory(imp)
	slot := h.HostSlot()
	require.NotZero(t, slot, "NewInMemory 应分配 host slot")

	h.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		seen = append(seen, req)
		return pluginabi.RPCResponse{ID: req.ID, Result: json.RawMessage(`{"pong":true}`)}
	})

	payload, err := json.Marshal(pluginabi.HostCallRequest{
		Slot:    slot,
		ID:      "r1",
		Method:  pluginabi.MethodHostLog,
		Payload: json.RawMessage(`{"msg":"hi"}`),
	})
	require.NoError(t, err)

	res, err := h.CallPlugin(pluginabi.MethodHostCall, payload)
	require.NoError(t, err)
	var resp pluginabi.RPCResponse
	require.NoError(t, json.Unmarshal(res, &resp))
	assert.Equal(t, "r1", resp.ID)
	assert.Empty(t, resp.Error)
	assert.JSONEq(t, `{"pong":true}`, string(resp.Result))
	assert.Equal(t, 0, pluginCalls, "host.call 不应转发给插件自身入口")

	require.Len(t, seen, 1)
	assert.Equal(t, pluginabi.MethodHostLog, seen[0].Method)
	assert.Equal(t, "r1", seen[0].ID)
	assert.JSONEq(t, `{"msg":"hi"}`, string(seen[0].Payload))

	// Handler panic is converted into an RPCResponse error, not a host crash.
	seen = nil
	h.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		panic("host boom")
	})
	res, err = h.CallPlugin(pluginabi.MethodHostCall, payload)
	require.NoError(t, err)
	var panicResp pluginabi.RPCResponse
	require.NoError(t, json.Unmarshal(res, &panicResp))
	assert.Contains(t, panicResp.Error, "host callback panic")
	assert.Equal(t, "r1", panicResp.ID)
}

func TestHostCallRejectsInvalidSlotAndPayload(t *testing.T) {
	h := NewInMemory(&InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"ok":true}`), nil
		},
	})
	badSlot := h.HostSlot() + 999999
	payload, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot:   badSlot,
		Method: pluginabi.MethodHostLog,
	})
	_, err := h.CallPlugin(pluginabi.MethodHostCall, payload)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid slot")

	missingMethod, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot: h.HostSlot(),
	})
	_, err = h.CallPlugin(pluginabi.MethodHostCall, missingMethod)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing method")

	_, err = h.CallPlugin(pluginabi.MethodHostCall, []byte("{not-json"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad payload")

	// Valid slot but no handler installed yet.
	valid, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot:   h.HostSlot(),
		Method: pluginabi.MethodHostLog,
	})
	_, err = h.CallPlugin(pluginabi.MethodHostCall, valid)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no host call handler")
}

func TestAdapterResponsesServeHostCallsAndErrors(t *testing.T) {
	imp := &InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{"result":"ok","host":[{"id":"h-start","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"b1"}}]}`), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"host":[{"id":"h-stop","method":"adapter.emit","payload":{"action":"bot_disconnected","bot_id":"b1"}}]}`), nil
			case pluginabi.MethodAdapterSend:
				return json.RawMessage(`{"result":{"message_id":"m1"},"host":[{"id":"h-send","method":"host.log","payload":{"msg":"send"}}]}`), nil
			case pluginabi.MethodAdapterAPI:
				return json.RawMessage(`{"result":{"ok":true},"host":[{"id":"h-api","method":"host.log","payload":{"msg":"api"}}]}`), nil
			case pluginabi.MethodAdapterInstances:
				return json.RawMessage(`{"result":[{"name":"instance-1","online":true}],"host":[{"id":"h-inst","method":"host.log","payload":{"msg":"inst"}}]}`), nil
			case pluginabi.MethodPluginSetup:
				return json.RawMessage(`{"error":"bad config"}`), nil
			case pluginabi.MethodPluginShutdown:
				return json.RawMessage(`{"error":"cannot shutdown"}`), nil
			case "adapter.fail":
				return json.RawMessage(`{"error":"boom","host":[{"id":"h-fail","method":"host.log","payload":{"msg":"still served"}}]}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := NewInMemory(imp)

	var seen []string
	h.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		seen = append(seen, req.ID)
		return pluginabi.RPCResponse{ID: req.ID}
	})

	res, err := h.CallPlugin(pluginabi.MethodAdapterStart, []byte(`{}`))
	require.NoError(t, err)
	assert.JSONEq(t, `"ok"`, string(res))

	_, err = h.CallPlugin(pluginabi.MethodAdapterStop, []byte(`{"reason":"test"}`))
	require.NoError(t, err)

	res, err = h.CallPlugin(pluginabi.MethodAdapterSend, []byte(`{}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"message_id":"m1"}`, string(res))

	res, err = h.CallPlugin(pluginabi.MethodAdapterAPI, []byte(`{}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"ok":true}`, string(res))

	res, err = h.CallPlugin(pluginabi.MethodAdapterInstances, nil)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"instance-1","online":true}]`, string(res))

	assert.Equal(t, []string{"h-start", "h-stop", "h-send", "h-api", "h-inst"}, seen)

	// plugin.setup / plugin.shutdown protocol errors become Go errors.
	err = h.Setup(json.RawMessage(`{}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad config")

	_, err = h.CallPlugin(pluginabi.MethodPluginShutdown, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot shutdown")

	// Host calls in an error response are still served before the error returns.
	seen = nil
	_, err = h.CallPlugin("adapter.fail", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
	assert.Equal(t, []string{"h-fail"}, seen)
}

func TestShutdownDeliveredOnceOnShutdownAndUnload(t *testing.T) {
	shutdownCalls := 0
	imp := &InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			if method == pluginabi.MethodPluginShutdown {
				shutdownCalls++
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}

	h := NewInMemory(imp)
	h.Shutdown()
	h.Shutdown()
	h.Unload()
	h.Unload()
	h.Shutdown()
	assert.Equal(t, 1, shutdownCalls, "Shutdown/Unload 合计只应送达一次 plugin.shutdown")
	assert.True(t, h.Closed())

	// Unload alone must deliver plugin.shutdown before closing.
	h2 := NewInMemory(imp)
	h2.Unload()
	h2.Unload()
	assert.Equal(t, 2, shutdownCalls, "Unload 自身也应送达一次 plugin.shutdown")

	// Host.ShutdownAll and Host.UnloadPath deliver shutdown through Unload.
	host := New(nil)
	h3 := NewInMemory(imp)
	host.loaded["p3"] = h3
	host.ShutdownAll()
	assert.Equal(t, 3, shutdownCalls)
	assert.True(t, h3.Closed())

	h4 := NewInMemory(imp)
	host.loaded["p4"] = h4
	assert.True(t, host.UnloadPath("p4"))
	assert.Equal(t, 4, shutdownCalls)
	assert.True(t, h4.Closed())
}
