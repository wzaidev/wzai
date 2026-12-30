package wzai

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
)

func startExternalPlughost(t *testing.T, name string, cfg map[string]any) *Runtime {
	t.Helper()
	dir := t.TempDir()
	doc := map[string]any{
		"prefix": ".",
		"external": map[string]any{
			name: map[string]any{"config": cfg},
		},
	}
	raw, err := yaml.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), raw, 0o644))
	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	t.Cleanup(func() {
		rt.Stop("test")
		rt.Wait()
	})
	return rt
}

func TestExternalPluginPriorityFromRegisterAndEventStop(t *testing.T) {
	dir := t.TempDir()
	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()

	var sawQuote bool
	var sawReplySegment bool
	var logHosts []string
	runPluginCalls := func(method string, payload json.RawMessage) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodPluginRegister:
			return json.RawMessage(`{"name":"ext_priority","version":"1","priority":5}`), nil
		case pluginabi.MethodPluginSetup:
			return json.RawMessage(`{"result":"ok"}`), nil
		case pluginabi.MethodEventDispatch:
			var ev map[string]any
			_ = json.Unmarshal(payload, &ev)
			sawQuote = ev["quote_id"] == "q-42"
			if msg, ok := ev["message"].(map[string]any); ok {
				if segs, ok := msg["segments"].([]any); ok {
					for _, seg := range segs {
						if sm, ok := seg.(map[string]any); ok && sm["type"] == "reply" {
							sawReplySegment = true
						}
					}
				}
			}
			return json.RawMessage(`{"result":{"handled":true},"host":[{"id":"log-1","method":"host.log","payload":{"msg":"stopped"}}]}`), nil
		case pluginabi.MethodPluginPoll:
			return json.RawMessage(`{"host":[]}`), nil
		case pluginabi.MethodPluginShutdown:
			return json.RawMessage(`{"result":"ok"}`), nil
		}
		return json.RawMessage(`{"result":"ok"}`), nil
	}

	imp := &pluginhost.InMemoryPlugin{Handle: runPluginCalls}
	h := pluginhost.NewInMemory(imp)
	info, err := h.Register()
	require.NoError(t, err)
	assert.Equal(t, 5, info.Priority, "plugin.register priority must be parsed")
	p := rt.wrapExternalPlugin(info, h)
	assert.Equal(t, 5, p.Priority)
	require.NoError(t, rt.LoadPluginForTest(p))

	h.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		logHosts = append(logHosts, req.ID)
		return pluginabi.RPCResponse{ID: req.ID}
	})

	var highPriorityCalled atomic.Bool
	rt.Bus().Register("message.private", func(ev *core.Event) {
		highPriorityCalled.Store(true)
	}, "test-high", 100)

	ev := &core.Event{
		Kind:        core.KindMessage,
		Type:        "message.private",
		Routes:      []string{"message.private"},
		MessageType: "private",
		UserID:      "u1",
		QuoteID:     "q-42",
		Message: &core.Message{Segments: []core.Segment{
			{Type: "reply", Data: map[string]string{"id": "q-42"}},
			{Type: "text", Data: map[string]string{"text": "hi"}},
		}},
	}
	rt.Bus().DispatchDirect(ev)
	assert.True(t, ev.Stopped, "event.dispatch handled:true must stop the event")
	assert.False(t, highPriorityCalled.Load(), "higher-priority handlers must not run after stop")
	assert.True(t, sawQuote, "serializeEvent must include quote_id")
	assert.True(t, sawReplySegment, "serialized message must keep reply segments")
	assert.Equal(t, []string{"log-1"}, logHosts, "host calls in event responses must still run")

	// Config priority (non-zero) overrides register priority; zero falls back.
	rt.cfg.External = map[string]core.ExternalPluginConfig{
		"ext_priority": {Enabled: true, Priority: 12, Config: map[string]any{"poll": false}},
	}
	h2 := pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":"ok"}`), nil
		},
	})
	defer h2.Unload()
	p2 := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: "ext_priority", Version: "1", Priority: 5}, h2)
	assert.Equal(t, 12, p2.Priority, "non-zero external config priority overrides register priority")

	h3 := pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":"ok"}`), nil
		},
	})
	defer h3.Unload()
	p3 := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: "ext_priority_default", Version: "1", Priority: 9}, h3)
	assert.Equal(t, 9, p3.Priority, "info priority is used when config priority is zero")
}

func TestExternalPluginPollDeliversHostCallResults(t *testing.T) {
	name := "ext_poll_roundtrip"
	rt := startExternalPlughost(t, name, map[string]any{"poll_interval_ms": 15})

	var mu sync.Mutex
	var pollPayloads [][]byte
	var sawReq1, sawReq2, sentReq2, sawEmptyAfter bool
	var req1Result string
	pollCalls := 0
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodPluginSetup:
				return json.RawMessage(`{"result":"ok"}`), nil
			case pluginabi.MethodEventDispatch:
				return json.RawMessage(`{"result":{"handled":false},"host":[{"id":"req1","method":"host.runtimeInfo","payload":{}}]}`), nil
			case pluginabi.MethodPluginPoll:
				mu.Lock()
				defer mu.Unlock()
				pollCalls++
				pollPayloads = append(pollPayloads, append([]byte(nil), payload...))
				if strings.TrimSpace(string(payload)) == "{}" && sawReq2 {
					sawEmptyAfter = true
				}
				var parsed struct {
					Responses []struct {
						ID     string          `json:"id"`
						Result json.RawMessage `json:"result"`
						Error  string          `json:"error"`
					} `json:"responses"`
				}
				_ = json.Unmarshal(payload, &parsed)
				for _, r := range parsed.Responses {
					switch r.ID {
					case "req1":
						sawReq1 = true
						req1Result = string(r.Result)
						if !sentReq2 {
							sentReq2 = true
							return json.RawMessage(`{"result":"ok","host":[{"id":"req2","method":"host.log","payload":{"msg":"followup"}}]}`), nil
						}
					case "req2":
						sawReq2 = true
					}
				}
				return json.RawMessage(`{"host":[]}`), nil
			case pluginabi.MethodPluginShutdown:
				return json.RawMessage(`{"result":"ok"}`), nil
			}
			return json.RawMessage(`{"result":"ok"}`), nil
		},
	}
	h := pluginhost.NewInMemory(imp)
	p := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: name, Version: "1"}, h)
	require.NoError(t, rt.LoadPluginForTest(p))

	ev := &core.Event{Kind: core.KindMessage, Type: "message.private", Routes: []string{"message.private"}}
	rt.Bus().DispatchDirect(ev)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return sawReq1 && sawReq2 && sawEmptyAfter
	}, 3*time.Second, 5*time.Millisecond)

	mu.Lock()
	assert.False(t, ev.Stopped)
	assert.Contains(t, req1Result, `"version":"wzai"`, "responses must carry the raw host-call result JSON")
	seenEmpty := false
	for i, raw := range pollPayloads {
		s := strings.TrimSpace(string(raw))
		if i > 0 && s == "{}" {
			seenEmpty = true
			break
		}
		if !strings.Contains(s, "responses") {
			assert.Equal(t, "{}", s, "empty response queues must send {} instead of an empty responses array")
		}
	}
	assert.True(t, seenEmpty, "poll payload must return to {} after responses are acknowledged")
	assert.GreaterOrEqual(t, pollCalls, 2)
	mu.Unlock()

	// Stop must stop polling and unload cleanly.
	require.NoError(t, rt.Plugins().Disable(name))
	mu.Lock()
	afterStop := pollCalls
	mu.Unlock()
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	later := pollCalls
	mu.Unlock()
	assert.Equal(t, afterStop, later, "no poll calls after cleanup")
	assert.True(t, h.Closed())
}

func TestExternalPluginPollCapBoundsQueue(t *testing.T) {
	state := &externalPluginState{}
	for i := 0; i < maxPluginPollPendingResponses+44; i++ {
		state.recordHostCallResult(
			pluginabi.RPCRequest{ID: fmt.Sprintf("r%d", i)},
			pluginabi.RPCResponse{Result: json.RawMessage(`{"ok":true}`)},
		)
	}
	// Empty ids never enter the queue.
	state.recordHostCallResult(pluginabi.RPCRequest{}, pluginabi.RPCResponse{Error: "ignored"})
	pending := state.drainPending()
	require.Len(t, pending, maxPluginPollPendingResponses)
	assert.Equal(t, "r44", pending[0].ID, "queue keeps the newest responses when full")
	assert.Equal(t, fmt.Sprintf("r%d", maxPluginPollPendingResponses+43), pending[len(pending)-1].ID)
	assert.Nil(t, state.drainPending(), "draining clears the queue")
	assert.JSONEq(t, `{}`, string(state.nextPollPayload()))
}

func TestExternalPluginPollUnsupportedStopsQuietly(t *testing.T) {
	cases := []struct {
		name   string
		result string
		err    error
	}{
		{name: "envelope", result: `{"error":"unknown method: plugin.poll"}`, err: nil},
		{name: "not_implemented", result: `{"error":"not implemented"}`, err: nil},
		{name: "go_error", err: fmt.Errorf("unsupported method plugin.poll")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "ext_poll_old_" + tc.name
			rt := startExternalPlughost(t, name, map[string]any{"poll_interval_ms": 5})
			var pollCalls atomic.Int64
			var shutdowns atomic.Int64
			h := pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
				Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
					switch method {
					case pluginabi.MethodPluginPoll:
						pollCalls.Add(1)
						if tc.err != nil {
							return nil, tc.err
						}
						return json.RawMessage(tc.result), nil
					case pluginabi.MethodPluginShutdown:
						shutdowns.Add(1)
						return json.RawMessage(`{"result":"ok"}`), nil
					}
					return json.RawMessage(`{"result":"ok"}`), nil
				},
			})
			p := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: name, Version: "1"}, h)
			require.NoError(t, rt.LoadPluginForTest(p))
			require.Eventually(t, func() bool { return pollCalls.Load() >= 1 }, time.Second, 2*time.Millisecond)
			time.Sleep(60 * time.Millisecond)
			assert.Equal(t, int64(1), pollCalls.Load(), "legacy plugin.poll must stop after one unsupported reply")
			require.NoError(t, rt.Plugins().Disable(name))
			assert.Equal(t, int64(1), shutdowns.Load())
		})
	}
}

func TestExternalPluginEventAndPollAreSerialized(t *testing.T) {
	name := "ext_poll_serial"
	rt := startExternalPlughost(t, name, map[string]any{"poll_interval_ms": 1})
	var inFlight atomic.Int32
	var overlap atomic.Bool
	var pollCalls atomic.Int64
	enter := func() {
		if inFlight.Add(1) > 1 {
			overlap.Store(true)
		}
		time.Sleep(time.Millisecond)
	}
	leave := func() { inFlight.Add(-1) }
	h := pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodPluginShutdown:
				return json.RawMessage(`{"result":"ok"}`), nil
			}
			enter()
			defer leave()
			if method == pluginabi.MethodPluginPoll {
				pollCalls.Add(1)
				return json.RawMessage(`{"host":[]}`), nil
			}
			return json.RawMessage(`{"result":"ok"}`), nil
		},
	})
	p := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: name, Version: "1"}, h)
	require.NoError(t, rt.LoadPluginForTest(p))

	const events = 20
	var wg sync.WaitGroup
	for i := 0; i < events; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rt.Bus().DispatchDirect(&core.Event{Kind: core.KindMessage, Type: "message.private", Routes: []string{"message.private"}})
		}()
	}
	wg.Wait()
	require.Eventually(t, func() bool { return pollCalls.Load() > 0 }, time.Second, 2*time.Millisecond)
	time.Sleep(25 * time.Millisecond)
	require.NoError(t, rt.Plugins().Disable(name))
	assert.False(t, overlap.Load(), "event.dispatch and plugin.poll must never overlap in the native plugin")
	assert.GreaterOrEqual(t, pollCalls.Load(), int64(1))
}

func TestExternalPluginPollTimeoutStopsAndCleanupReturns(t *testing.T) {
	name := "ext_poll_timeout"
	rt := startExternalPlughost(t, name, map[string]any{
		"poll_interval_ms": 5,
		"poll_timeout_ms":  20,
	})
	block := make(chan struct{})
	var polls atomic.Int64
	h := pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodPluginPoll:
				polls.Add(1)
				<-block
				return json.RawMessage(`{"host":[]}`), nil
			case pluginabi.MethodPluginShutdown:
				return json.RawMessage(`{"result":"ok"}`), nil
			}
			return json.RawMessage(`{"result":"ok"}`), nil
		},
	})
	p := rt.wrapExternalPlugin(pluginhost.PluginInfo{Name: name, Version: "1"}, h)
	require.NoError(t, rt.LoadPluginForTest(p))
	require.Eventually(t, func() bool { return polls.Load() >= 1 }, time.Second, 2*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int64(1), polls.Load(), "poll loop must stop after timeout without re-polling")

	// Cleanup must not hang forever on a timed-out poll call; shutdown/unload
	// is deferred until the stuck call returns, and polling stays stopped.
	done := make(chan error, 1)
	go func() {
		done <- rt.Plugins().Disable(name)
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("plugin cleanup blocked after plugin.poll timeout")
	}
	close(block)
	require.Eventually(t, func() bool { return h.Closed() }, time.Second, 5*time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int64(1), polls.Load(), "timed-out poll loop must stay stopped")
}
