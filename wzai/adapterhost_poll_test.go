package wzai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
)

func createExternalAdapterForTest(t *testing.T, name string, imp *pluginhost.InMemoryPlugin, cfg map[string]any) (core.Adapter, *pluginhost.Handle) {
	t.Helper()
	h := pluginhost.NewInMemory(imp)
	t.Cleanup(h.Unload)
	r := &Runtime{logger: discardLogger()}
	r.registerExternalAdapter(pluginhost.PluginInfo{Name: name, Version: "1", Kind: "adapter"}, h)
	def, ok := core.GetAdapterDefinition(name)
	require.True(t, ok, "external adapter should be registered")
	ad, err := def.Create(core.AdapterCreateContext{Config: cfg, Logger: discardLogger()})
	require.NoError(t, err)
	return ad, h
}

func pollEventResponse(eventJSON string) string {
	return `{"result":"ok","host":[{"id":"evt","method":"adapter.emit","payload":{"action":"event","event":` + eventJSON + `}}]}`
}

func TestExternalAdapterPollDeliversAsyncEventMetadata(t *testing.T) {
	name := uniqueAdapterName("extpoll")
	var queueMu sync.Mutex
	var queue []string
	enqueue := func(resp string) {
		queueMu.Lock()
		queue = append(queue, resp)
		queueMu.Unlock()
	}
	var pollCalls atomic.Int64
	var stopCalls atomic.Int64
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{
					"result":"ok",
					"host":[
						{"id":"s1","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":1000,"nickname":"Bot"}}
					]
				}`), nil
			case pluginabi.MethodAdapterPoll:
				pollCalls.Add(1)
				queueMu.Lock()
				defer queueMu.Unlock()
				if len(queue) == 0 {
					return json.RawMessage(`{"host":[]}`), nil
				}
				res := queue[0]
				queue = queue[1:]
				return json.RawMessage(res), nil
			case pluginabi.MethodAdapterStop:
				stopCalls.Add(1)
				return json.RawMessage(`{
					"result":"ok",
					"host":[
						{"id":"s2","method":"adapter.emit","payload":{"action":"bot_disconnected","bot_id":"1000","reason":"plugin-stop"}}
					]
				}`), nil
			default:
				return json.RawMessage(`{"ok":true}`), nil
			}
		},
	}
	ad, _ := createExternalAdapterForTest(t, name, imp, map[string]any{"poll_interval_ms": 5})

	eventsCh := make(chan *core.Event, 4)
	connectedCh := make(chan *core.Bot, 1)
	disconnectedCh := make(chan string, 1)
	bus := core.NewEventBus(discardLogger())
	bus.Register("message.group", func(ev *core.Event) { eventsCh <- ev }, "test", 100)
	actx := core.NewAdapterContext(name, bus, core.NewCapabilityRegistry(), &core.RuntimeHooks{
		Logger: discardLogger(),
		OnBotConnected: func(b *core.Bot) {
			connectedCh <- b
		},
		OnBotDisconnected: func(b *core.Bot, reason string) {
			disconnectedCh <- b.ID + ":" + reason
		},
	})
	require.NoError(t, ad.Start(actx))
	var bot *core.Bot
	select {
	case bot = <-connectedCh:
	case <-time.After(time.Second):
		t.Fatal("start host array did not register bot")
	}
	require.NotNil(t, bot)
	assert.Equal(t, "1000", bot.ID)
	assert.Equal(t, "Bot", bot.Nickname)

	enqueue(`{
		"result":"ok",
		"host":[
			{"id":"evt1","method":"adapter.emit","payload":{"action":"event","event":{
				"kind":"message","type":"message.group","bot_id":1000,
				"message_type":"group","sub_type":"normal",
				"user_id":2000,"group_id":999000,"group_name":"Demo Group",
				"message_id":55,"time":"1710000000999",
				"raw_message":"hello [@bot]",
				"sender":{"user_id":2000,"nickname":"nick","card":"card","role":"owner"},
				"message":[
					{"type":"text","data":{"text":"hello "}},
					{"type":"at","data":{"qq":"1000","display":"@bot"}},
					{"type":"image","data":{"id":"img-1","file":"img-1","url":"https://example.test/pic.png","name":"pic.png","size":12}},
					{"type":"reply","data":{"id":"42"}}
				],
				"mentioned":["1000","2001"]
			}}}
		]
	}`)

	var ev *core.Event
	select {
	case ev = <-eventsCh:
	case <-time.After(time.Second):
		t.Fatal("polled async event was not dispatched")
	}
	assert.Equal(t, name, ev.Adapter)
	assert.Equal(t, "message", ev.Kind)
	assert.Equal(t, "message.group", ev.Type)
	assert.Contains(t, ev.Routes, name+":message.group")
	assert.Equal(t, "1000", ev.BotID)
	require.NotNil(t, ev.Bot)
	assert.Equal(t, "1000", ev.Bot.ID)
	assert.Equal(t, "group", ev.MessageType)
	assert.Equal(t, "normal", ev.SubType)
	assert.Equal(t, "2000", ev.UserID)
	assert.Equal(t, "999000", ev.GroupID)
	assert.Equal(t, "Demo Group", ev.GroupName)
	assert.Equal(t, "55", ev.MessageID)
	assert.Equal(t, int64(1710000000), ev.Time, "millisecond string time should normalize to seconds")
	assert.Equal(t, "hello [@bot]", ev.RawMessage)
	assert.Equal(t, "owner", ev.Sender.Role)
	assert.Equal(t, "2000", ev.Sender.UserID)
	assert.Equal(t, "nick", ev.Sender.Nickname)
	assert.Equal(t, "card", ev.Sender.Card)
	assert.True(t, ev.IsToMe, "at/mentioned bot should set IsToMe")
	assert.Equal(t, []string{"1000", "2001"}, ev.At)
	assert.Equal(t, "42", ev.QuoteID)
	require.NotNil(t, ev.Message)
	assert.Equal(t, "hello ", ev.Message.Text())
	imgs := ev.Message.FilterByType("image")
	require.Len(t, imgs, 1)
	assert.Equal(t, "img-1", imgs[0].Data["file"])
	assert.Equal(t, "https://example.test/pic.png", imgs[0].Data["url"])
	require.NotNil(t, imgs[0].Attach)
	assert.Equal(t, "img-1", imgs[0].Attach.ID)
	assert.Equal(t, "https://example.test/pic.png", imgs[0].Attach.URL)
	assert.Equal(t, int64(12), imgs[0].Attach.Size)
	assert.Equal(t, "pic.png", imgs[0].Attach.Name)

	require.NoError(t, ad.Stop("host-stop"))
	select {
	case got := <-disconnectedCh:
		assert.Equal(t, "1000:plugin-stop", got)
	case <-time.After(time.Second):
		t.Fatal("stop host array did not disconnect bot")
	}
	assert.Equal(t, int64(1), stopCalls.Load())
	afterStop := pollCalls.Load()
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, afterStop, pollCalls.Load(), "poll loop must stop and not call the plugin after Stop")
}

func TestExternalAdapterPollEventMappingFallbacksAndNoFirstBot(t *testing.T) {
	name := uniqueAdapterName("extpollmap")
	var queueMu sync.Mutex
	var queue []string
	enqueue := func(resp string) {
		queueMu.Lock()
		queue = append(queue, resp)
		queueMu.Unlock()
	}
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{"result":"ok","host":[{"id":"s","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"b1"}}]}`), nil
			case pluginabi.MethodAdapterPoll:
				queueMu.Lock()
				defer queueMu.Unlock()
				if len(queue) == 0 {
					return json.RawMessage(`{"host":[]}`), nil
				}
				res := queue[0]
				queue = queue[1:]
				return json.RawMessage(res), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"result":"ok"}`), nil
			default:
				return json.RawMessage(`{"ok":true}`), nil
			}
		},
	}
	ad, _ := createExternalAdapterForTest(t, name, imp, map[string]any{"poll_interval_ms": 5})

	eventsCh := make(chan *core.Event, 4)
	connectedCh := make(chan *core.Bot, 1)
	bus := core.NewEventBus(discardLogger())
	bus.Register("message", func(ev *core.Event) { eventsCh <- ev }, "test", 100)
	actx := core.NewAdapterContext(name, bus, core.NewCapabilityRegistry(), &core.RuntimeHooks{
		Logger:         discardLogger(),
		OnBotConnected: func(b *core.Bot) { connectedCh <- b },
	})
	require.NoError(t, ad.Start(actx))
	select {
	case <-connectedCh:
	case <-time.After(time.Second):
		t.Fatal("bot not connected")
	}

	// No bot_id: must NOT arbitrarily bind to the first registered bot.
	enqueue(pollEventResponse(`{
		"message_type":"group","group_id":"g1",
		"sender":{"user_id":2000,"nickname":"nick","role":"administrator"},
		"message":"hi there","time":1700000000123
	}`))
	var ev *core.Event
	select {
	case ev = <-eventsCh:
	case <-time.After(time.Second):
		t.Fatal("fallback event not dispatched")
	}
	assert.Equal(t, "", ev.BotID)
	assert.Nil(t, ev.Bot, "missing bot_id must not fall back to first bot")
	assert.Equal(t, "message.group", ev.Type)
	assert.Equal(t, "group", ev.MessageType)
	assert.Equal(t, "g1", ev.GroupID)
	assert.Equal(t, "2000", ev.UserID)
	assert.Equal(t, "2000", ev.Sender.UserID)
	assert.Equal(t, "nick", ev.Sender.Nickname)
	assert.Equal(t, "admin", ev.Sender.Role)
	assert.Equal(t, int64(1700000000), ev.Time)
	require.NotNil(t, ev.Message)
	assert.Equal(t, "hi there", ev.Message.Text())
	assert.Equal(t, "hi there", ev.RawMessage)

	// Top-level role alias, core.Message object shape, at -> IsToMe.
	enqueue(pollEventResponse(`{
		"kind":"message","type":"message.group","bot_id":"b1","message_type":"group","group_id":"g1",
		"role":"群主","sender":{"user_id":"u2"},
		"message":{"segments":[{"type":"text","data":{"text":"yo"}},{"type":"at","data":{"qq":"b1"}}],"raw_message":"yo"},
		"time":"1700000000"
	}`))
	select {
	case ev = <-eventsCh:
	case <-time.After(time.Second):
		t.Fatal("second fallback event not dispatched")
	}
	assert.Equal(t, "b1", ev.BotID)
	require.NotNil(t, ev.Bot)
	assert.Equal(t, "b1", ev.Bot.ID)
	assert.Equal(t, "owner", ev.Sender.Role)
	assert.Equal(t, []string{"b1"}, ev.At)
	assert.True(t, ev.IsToMe)
	require.NotNil(t, ev.Message)
	assert.Equal(t, "yo", ev.Message.Text())
	assert.Equal(t, "yo", ev.RawMessage)
	require.NoError(t, ad.Stop("test"))
}

func TestExternalAdapterPollBotDisconnected(t *testing.T) {
	name := uniqueAdapterName("extpolldisc")
	var sent atomic.Bool
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{"result":"ok","host":[{"id":"s","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"b1"}}]}`), nil
			case pluginabi.MethodAdapterPoll:
				if sent.CompareAndSwap(false, true) {
					return json.RawMessage(`{"result":"ok","host":[{"id":"d","method":"adapter.emit","payload":{"action":"bot_disconnected","bot_id":"b1","reason":"kicked"}}]}`), nil
				}
				return json.RawMessage(`{"host":[]}`), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"result":"ok"}`), nil
			default:
				return json.RawMessage(`{"ok":true}`), nil
			}
		},
	}
	ad, _ := createExternalAdapterForTest(t, name, imp, map[string]any{"poll_interval_ms": 5})
	var disconnects atomic.Int32
	discCh := make(chan string, 2)
	connectedCh := make(chan *core.Bot, 1)
	actx := core.NewAdapterContext(name, core.NewEventBus(discardLogger()), core.NewCapabilityRegistry(), &core.RuntimeHooks{
		Logger:         discardLogger(),
		OnBotConnected: func(b *core.Bot) { connectedCh <- b },
		OnBotDisconnected: func(b *core.Bot, reason string) {
			disconnects.Add(1)
			discCh <- b.ID + ":" + reason
		},
	})
	require.NoError(t, ad.Start(actx))
	select {
	case <-connectedCh:
	case <-time.After(time.Second):
		t.Fatal("bot not connected")
	}
	select {
	case got := <-discCh:
		assert.Equal(t, "b1:kicked", got)
	case <-time.After(time.Second):
		t.Fatal("polled bot_disconnected was not processed")
	}
	require.NoError(t, ad.Stop("teardown"))
	assert.Equal(t, int32(1), disconnects.Load(), "Stop fallback must not duplicate an already disconnected bot")
}

func TestExternalAdapterPollUnsupportedStopsQuietly(t *testing.T) {
	cases := []struct {
		name   string
		result string
		err    error
	}{
		{name: "envelope unknown method", result: `{"error":"unknown method: adapter.poll"}`, err: nil},
		{name: "go unsupported error", result: "", err: fmt.Errorf("unsupported method adapter.poll")},
		{name: "envelope not implemented", result: `{"error":"not implemented"}`, err: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := uniqueAdapterName("extpollold")
			var pollCalls atomic.Int64
			var stopCalls atomic.Int64
			imp := &pluginhost.InMemoryPlugin{
				Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
					switch method {
					case pluginabi.MethodAdapterStart:
						return json.RawMessage(`{"result":"ok","host":[{"id":"s","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"b1"}}]}`), nil
					case pluginabi.MethodAdapterPoll:
						pollCalls.Add(1)
						if tc.err != nil {
							return nil, tc.err
						}
						return json.RawMessage(tc.result), nil
					case pluginabi.MethodAdapterStop:
						stopCalls.Add(1)
						return json.RawMessage(`{"result":"ok"}`), nil
					default:
						return json.RawMessage(`{"ok":true}`), nil
					}
				},
			}
			ad, _ := createExternalAdapterForTest(t, name, imp, map[string]any{"poll_interval_ms": 5})
			actx := core.NewAdapterContext(name, core.NewEventBus(discardLogger()), core.NewCapabilityRegistry(), &core.RuntimeHooks{Logger: discardLogger()})
			require.NoError(t, ad.Start(actx))
			require.Eventually(t, func() bool { return pollCalls.Load() >= 1 }, time.Second, 2*time.Millisecond)
			time.Sleep(50 * time.Millisecond)
			assert.Equal(t, int64(1), pollCalls.Load(), "unsupported adapter.poll must stop polling after one attempt")
			require.NoError(t, ad.Stop("test"))
			assert.Equal(t, int64(1), stopCalls.Load())
		})
	}
}

func TestExternalAdapterPollErrorsBackoffAndRecover(t *testing.T) {
	name := uniqueAdapterName("extpollerr")
	var polls atomic.Int64
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{"result":"ok","host":[{"id":"s","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"b1"}}]}`), nil
			case pluginabi.MethodAdapterPoll:
				n := polls.Add(1)
				if n <= 2 {
					return json.RawMessage(`{"error":"temporary boom"}`), nil
				}
				if n == 3 {
					return json.RawMessage(pollEventResponse(`{
						"kind":"message","type":"message.private","bot_id":"b1",
						"message_type":"private","user_id":"u1","message":"recovered","time":1700000000
					}`)), nil
				}
				return json.RawMessage(`{"host":[]}`), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"result":"ok"}`), nil
			default:
				return json.RawMessage(`{"ok":true}`), nil
			}
		},
	}
	ad, _ := createExternalAdapterForTest(t, name, imp, map[string]any{"poll_interval_ms": 5})
	eventsCh := make(chan *core.Event, 1)
	bus := core.NewEventBus(discardLogger())
	bus.Register("message.private", func(ev *core.Event) { eventsCh <- ev }, "test", 100)
	actx := core.NewAdapterContext(name, bus, core.NewCapabilityRegistry(), &core.RuntimeHooks{Logger: discardLogger()})
	require.NoError(t, ad.Start(actx))
	select {
	case ev := <-eventsCh:
		require.NotNil(t, ev.Message)
		assert.Equal(t, "recovered", ev.Message.Text())
	case <-time.After(2 * time.Second):
		t.Fatal("poll loop did not recover after temporary errors")
	}
	assert.GreaterOrEqual(t, polls.Load(), int64(3))
	require.NoError(t, ad.Stop("test"))
}

func TestExternalAdapterConcurrentSendAndPollAreSerialized(t *testing.T) {
	name := uniqueAdapterName("extpollconc")
	var inFlight atomic.Int32
	var overlap atomic.Bool
	var sendSeq atomic.Int64
	var pollCalls atomic.Int64
	enter := func() {
		if inFlight.Add(1) > 1 {
			overlap.Store(true)
		}
		time.Sleep(time.Millisecond)
	}
	leave := func() { inFlight.Add(-1) }
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			enter()
			defer leave()
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{"result":"ok","host":[{"id":"s","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"b1"}}]}`), nil
			case pluginabi.MethodAdapterPoll:
				pollCalls.Add(1)
				return json.RawMessage(`{"host":[]}`), nil
			case pluginabi.MethodAdapterSend:
				seq := sendSeq.Add(1)
				return json.RawMessage(fmt.Sprintf(`{"result":{"message_id":"m-%d"}}`, seq)), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"result":"ok"}`), nil
			default:
				return json.RawMessage(`{"ok":true}`), nil
			}
		},
	}
	ad, _ := createExternalAdapterForTest(t, name, imp, map[string]any{"poll_interval_ms": 1})
	connectedCh := make(chan *core.Bot, 1)
	actx := core.NewAdapterContext(name, core.NewEventBus(discardLogger()), core.NewCapabilityRegistry(), &core.RuntimeHooks{
		Logger:         discardLogger(),
		OnBotConnected: func(b *core.Bot) { connectedCh <- b },
	})
	require.NoError(t, ad.Start(actx))
	var bot *core.Bot
	select {
	case bot = <-connectedCh:
	case <-time.After(time.Second):
		t.Fatal("bot not connected")
	}

	const sends = 25
	var wg sync.WaitGroup
	errCh := make(chan error, sends)
	for i := 0; i < sends; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sent, err := bot.SendMessage(core.MessageTarget{Type: "private", UserID: "u1"}, core.AsMessage(fmt.Sprintf("msg-%d", i)))
			if err != nil {
				errCh <- err
				return
			}
			if sent == nil || sent.MessageID == "" {
				errCh <- fmt.Errorf("empty sent message")
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return pollCalls.Load() > 0 }, time.Second, 2*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, ad.Stop("test"))
	assert.False(t, overlap.Load(), "plugin calls must be serialized across poll/send/stop")
	assert.Equal(t, int64(sends), sendSeq.Load())
	assert.GreaterOrEqual(t, pollCalls.Load(), int64(1))
}

func TestExternalAdapterPollEventReplyReentrantDoesNotDeadlock(t *testing.T) {
	name := uniqueAdapterName("extpollreply")
	var sends atomic.Int64
	var polled atomic.Bool
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{"result":"ok","host":[{"id":"s","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"b1"}}]}`), nil
			case pluginabi.MethodAdapterPoll:
				if polled.CompareAndSwap(false, true) {
					return json.RawMessage(pollEventResponse(`{
						"kind":"message","type":"message.private","bot_id":"b1",
						"message_type":"private","user_id":"u1","message":"ping","time":1700000000
					}`)), nil
				}
				return json.RawMessage(`{"host":[]}`), nil
			case pluginabi.MethodAdapterSend:
				sends.Add(1)
				return json.RawMessage(`{"result":{"message_id":"reply-1"}}`), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"result":"ok"}`), nil
			default:
				return json.RawMessage(`{"ok":true}`), nil
			}
		},
	}
	ad, _ := createExternalAdapterForTest(t, name, imp, map[string]any{"poll_interval_ms": 5})
	replyDone := make(chan error, 1)
	bus := core.NewEventBus(discardLogger())
	bus.Register("message.private", func(ev *core.Event) {
		_, err := ev.Reply("pong", false)
		replyDone <- err
	}, "test", 100)
	actx := core.NewAdapterContext(name, bus, core.NewCapabilityRegistry(), &core.RuntimeHooks{Logger: discardLogger()})
	require.NoError(t, ad.Start(actx))
	select {
	case err := <-replyDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("re-entrant send from polled event deadlocked")
	}
	assert.Equal(t, int64(1), sends.Load())
	require.NoError(t, ad.Stop("test"))
}

func TestExternalAdapterPollHostCallsArePermissionChecked(t *testing.T) {
	name := uniqueAdapterName("extpollperm")
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var allowSecond atomic.Bool
	var sentSecond atomic.Bool
	var polls atomic.Int64
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{"result":"ok","host":[{"id":"s","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"b1"}}]}`), nil
			case pluginabi.MethodAdapterPoll:
				n := polls.Add(1)
				if n == 1 {
					return json.RawMessage(`{"result":"ok","host":[
						{"id":"http1","method":"host.http","payload":{"method":"GET","url":"` + srv.URL + `"}},
						{"id":"evt1","method":"adapter.emit","payload":{"action":"event","event":{
							"kind":"message","type":"message.private","bot_id":"b1",
							"message_type":"private","user_id":"u1","message":"denied","time":1700000000
						}}}
					]}`), nil
				}
				if allowSecond.Load() && sentSecond.CompareAndSwap(false, true) {
					return json.RawMessage(`{"result":"ok","host":[
						{"id":"http2","method":"host.http","payload":{"method":"GET","url":"` + srv.URL + `"}},
						{"id":"evt2","method":"adapter.emit","payload":{"action":"event","event":{
							"kind":"message","type":"message.private","bot_id":"b1",
							"message_type":"private","user_id":"u1","message":"allowed","time":1700000000
						}}}
					]}`), nil
				}
				return json.RawMessage(`{"host":[]}`), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"result":"ok"}`), nil
			default:
				return json.RawMessage(`{"ok":true}`), nil
			}
		},
	}
	ad, h := createExternalAdapterForTest(t, name, imp, map[string]any{"poll_interval_ms": 5})
	eventsCh := make(chan *core.Event, 2)
	bus := core.NewEventBus(discardLogger())
	bus.Register("message.private", func(ev *core.Event) { eventsCh <- ev }, "test", 100)
	actx := core.NewAdapterContext(name, bus, core.NewCapabilityRegistry(), &core.RuntimeHooks{Logger: discardLogger()})
	require.NoError(t, ad.Start(actx))

	select {
	case ev := <-eventsCh:
		require.NotNil(t, ev.Message)
		assert.Equal(t, "denied", ev.Message.Text())
	case <-time.After(time.Second):
		t.Fatal("first poll event not dispatched")
	}
	assert.Equal(t, int64(0), hits.Load(), "sensitive host.http in poll response must be denied without grant")

	h.SetGrantedPermissions([]string{"network"})
	allowSecond.Store(true)
	select {
	case ev := <-eventsCh:
		require.NotNil(t, ev.Message)
		assert.Equal(t, "allowed", ev.Message.Text())
	case <-time.After(time.Second):
		t.Fatal("second poll event not dispatched")
	}
	require.Eventually(t, func() bool { return hits.Load() >= 1 }, time.Second, 2*time.Millisecond)
	require.NoError(t, ad.Stop("test"))
}

func TestExternalAdapterPollTimeoutStopsPollingAndStopReturns(t *testing.T) {
	name := uniqueAdapterName("extpollto")
	block := make(chan struct{})
	var polls atomic.Int64
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{"result":"ok","host":[{"id":"s","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"b1"}}]}`), nil
			case pluginabi.MethodAdapterPoll:
				polls.Add(1)
				<-block
				return json.RawMessage(`{"host":[]}`), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"result":"ok"}`), nil
			default:
				return json.RawMessage(`{"ok":true}`), nil
			}
		},
	}
	ad, _ := createExternalAdapterForTest(t, name, imp, map[string]any{
		"poll_interval_ms": 5,
		"poll_timeout_ms":  20,
		"poll_timeout":     "20ms",
		"poll_interval":    "5ms",
	})
	actx := core.NewAdapterContext(name, core.NewEventBus(discardLogger()), core.NewCapabilityRegistry(), &core.RuntimeHooks{Logger: discardLogger()})
	require.NoError(t, ad.Start(actx))
	require.Eventually(t, func() bool { return polls.Load() >= 1 }, time.Second, 2*time.Millisecond)

	stopDone := make(chan struct{})
	go func() {
		_ = ad.Stop("timeout")
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("Stop blocked on a timed-out adapter.poll call")
	}
	close(block)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int64(1), polls.Load(), "poll loop must stop after timeout without re-polling")
}
