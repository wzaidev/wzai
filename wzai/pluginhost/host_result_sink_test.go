package pluginhost

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/pluginabi"
)

func TestHostCallResultSinkCapturesOnCallAndBuiltinPaths(t *testing.T) {
	h := NewInMemory(&InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":"ok"}`), nil
		},
	})
	type captured struct {
		req  pluginabi.RPCRequest
		resp pluginabi.RPCResponse
	}
	var got []captured
	h.SetHostCallResultSink(func(req pluginabi.RPCRequest, resp pluginabi.RPCResponse) {
		got = append(got, captured{req: req, resp: resp})
	})
	h.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		switch req.Method {
		case pluginabi.MethodHostLog:
			return pluginabi.RPCResponse{ID: req.ID, Result: json.RawMessage(`{"logged":true}`)}
		case "host.fail":
			return pluginabi.RPCResponse{ID: req.ID, Error: "boom"}
		}
		return pluginabi.RPCResponse{ID: req.ID, Error: "unknown method"}
	})

	// onCall branch with an id is captured; empty id is ignored.
	h.serveHostCalls([]pluginabi.RPCRequest{
		{ID: "h1", Method: pluginabi.MethodHostLog, Payload: json.RawMessage(`{"msg":"a"}`)},
		{ID: "", Method: pluginabi.MethodHostLog},
		{ID: "h2", Method: "host.fail"},
	})
	require.Len(t, got, 2)
	assert.Equal(t, "h1", got[0].resp.ID)
	assert.JSONEq(t, `{"logged":true}`, string(got[0].resp.Result))
	assert.Equal(t, "h2", got[1].resp.ID)
	assert.Equal(t, "boom", got[1].resp.Error)

	// builtinHostResponse branch (permission denial) is captured with id.
	got = nil
	h.serveHostCalls([]pluginabi.RPCRequest{
		{ID: "denied1", Method: pluginabi.MethodHostExec, Payload: json.RawMessage(`{"command":"echo"}`)},
	})
	require.Len(t, got, 1)
	assert.Equal(t, "denied1", got[0].req.ID)
	assert.Equal(t, "denied1", got[0].resp.ID)
	assert.Contains(t, got[0].resp.Error, "permission denied")
}

func TestHostCallResultSinkCapturesSyncHostCallFallback(t *testing.T) {
	h := NewInMemory(&InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":"ok"}`), nil
		},
	})
	var got []pluginabi.RPCResponse
	h.SetHostCallResultSink(func(req pluginabi.RPCRequest, resp pluginabi.RPCResponse) {
		got = append(got, resp)
	})
	h.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		return pluginabi.RPCResponse{ID: req.ID, Result: json.RawMessage(`{"pong":true}`)}
	})
	payload, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot:   h.HostSlot(),
		ID:     "sync1",
		Method: pluginabi.MethodHostLog,
	})
	_, err := h.CallPlugin(pluginabi.MethodHostCall, payload)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "sync1", got[0].ID)
	assert.JSONEq(t, `{"pong":true}`, string(got[0].Result))
}

func TestDispatchEventResultUnwrapsAndCapturesHostCalls(t *testing.T) {
	var hostSeen []string
	h := NewInMemory(&InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			if method == pluginabi.MethodEventDispatch {
				return json.RawMessage(`{"result":{"handled":true},"host":[{"id":"ev1","method":"host.log","payload":{"msg":"from-event"}}]}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	})
	h.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		hostSeen = append(hostSeen, req.ID)
		return pluginabi.RPCResponse{ID: req.ID, Result: json.RawMessage(`{"logged":true}`)}
	})
	var results []pluginabi.RPCResponse
	h.SetHostCallResultSink(func(req pluginabi.RPCRequest, resp pluginabi.RPCResponse) {
		results = append(results, resp)
	})

	res, err := h.DispatchEventResult(json.RawMessage(`{"type":"message"}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"handled":true}`, string(res))
	assert.Equal(t, []string{"ev1"}, hostSeen)
	require.Len(t, results, 1)
	assert.Equal(t, "ev1", results[0].ID)
	assert.JSONEq(t, `{"logged":true}`, string(results[0].Result))

	// Envelope error becomes a Go error while still serving host calls.
	h2 := NewInMemory(&InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"error":"dispatch failed","host":[{"id":"ev2","method":"host.log"}]}`), nil
		},
	})
	var sinkIDs []string
	h2.SetHostCallResultSink(func(req pluginabi.RPCRequest, resp pluginabi.RPCResponse) {
		sinkIDs = append(sinkIDs, req.ID)
	})
	h2.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		return pluginabi.RPCResponse{ID: req.ID}
	})
	_, err = h2.DispatchEventResult(json.RawMessage(`{}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dispatch failed")
	assert.Equal(t, []string{"ev2"}, sinkIDs)

	// Transport errors propagate.
	h3 := NewInMemory(&InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return nil, errors.New("native boom")
		},
	})
	_, err = h3.DispatchEventResult(json.RawMessage(`{}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "native boom")
}
