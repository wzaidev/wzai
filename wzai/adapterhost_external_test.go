package wzai

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
)

var testAdapterSeq atomic.Int64

func uniqueAdapterName(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, testAdapterSeq.Add(1))
}

func TestExternalAdapterStartRegistersBotAndHandlesHostArrays(t *testing.T) {
	name := uniqueAdapterName("extadapter")
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{
					"result":"ok",
					"host":[
						{"id":"e1","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"bot-1","nickname":"Nick"}}
					]
				}`), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{
					"result":"ok",
					"host":[
						{"id":"e2","method":"adapter.emit","payload":{"action":"bot_disconnected","bot_id":"bot-1","reason":"plugin-stop"}}
					]
				}`), nil
			case pluginabi.MethodAdapterSend:
				return json.RawMessage(`{
					"result":{"message_id":"m-1"},
					"host":[
						{"id":"e3","method":"adapter.emit","payload":{"action":"event","event":{
							"kind":"message","type":"message.private","bot_id":"bot-1",
							"message_type":"private","user_id":"u1","raw_message":"from-send","time":1700000000
						}}}
					]
				}`), nil
			case pluginabi.MethodAdapterInstances:
				return json.RawMessage(`{
					"result":[{"name":"inst-1","bot_id":"bot-1","online":true}],
					"host":[
						{"id":"e4","method":"adapter.emit","payload":{"action":"event","event":{
							"kind":"message","type":"message.private","bot_id":"bot-1",
							"message_type":"private","user_id":"u1","raw_message":"from-instances","time":1700000000
						}}}
					]
				}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := pluginhost.NewInMemory(imp)
	defer h.Unload()

	r := &Runtime{logger: discardLogger()}
	r.registerExternalAdapter(pluginhost.PluginInfo{Name: name, Version: "1", Kind: "adapter"}, h)
	def, ok := core.GetAdapterDefinition(name)
	require.True(t, ok, "外部适配器应注册到 core adapter registry")
	ad, err := def.Create(core.AdapterCreateContext{Config: map[string]any{"instances": []any{map[string]any{"nick": "x"}}}, Logger: discardLogger()})
	require.NoError(t, err)

	var connected []*core.Bot
	var disconnected []*core.Bot
	var reasons []string
	var events []*core.Event
	bus := core.NewEventBus(discardLogger())
	bus.Register("message.private", func(ev *core.Event) {
		events = append(events, ev)
	}, "test", 100)
	actx := core.NewAdapterContext(name, bus, core.NewCapabilityRegistry(), &core.RuntimeHooks{
		Logger: discardLogger(),
		OnBotConnected: func(b *core.Bot) {
			connected = append(connected, b)
		},
		OnBotDisconnected: func(b *core.Bot, reason string) {
			disconnected = append(disconnected, b)
			reasons = append(reasons, reason)
		},
	})

	require.NoError(t, ad.Start(actx))
	require.Len(t, connected, 1, "adapter.start 响应中的 host 数组应触发 adapter.emit bot_connected")
	bot := connected[0]
	assert.Equal(t, "bot-1", bot.ID)
	assert.Equal(t, name, bot.Adapter)
	assert.Equal(t, "Nick", bot.Nickname)
	assert.True(t, bot.Online)
	require.NotNil(t, bot.SendMessage)

	// adapter.send response host array must be served too; the wrapped result
	// must still decode into core.SentMessage.
	sent, err := bot.SendMessage(core.MessageTarget{Type: "private", UserID: "u1"}, core.AsMessage("hello"))
	require.NoError(t, err)
	require.NotNil(t, sent)
	assert.Equal(t, "m-1", sent.MessageID)
	require.Len(t, events, 1, "adapter.send 响应中的 host 数组应触发 adapter.emit event")
	assert.Equal(t, "from-send", events[0].RawMessage)
	assert.Equal(t, "u1", events[0].UserID)
	assert.Equal(t, int64(1700000000), events[0].Time)

	// adapter.instances response: wrapped result is unwrapped and its host
	// array is served as well.
	reporter, ok := ad.(core.InstanceReporter)
	require.True(t, ok)
	insts := reporter.Instances()
	require.Len(t, insts, 1)
	assert.Equal(t, "inst-1", insts[0].Name)
	assert.Equal(t, "bot-1", insts[0].BotID)
	assert.True(t, insts[0].Online)
	require.Len(t, events, 2, "adapter.instances 响应中的 host 数组应触发 adapter.emit event")
	assert.Equal(t, "from-instances", events[1].RawMessage)

	// adapter.stop response host array disconnects the bot exactly once.
	require.NoError(t, ad.Stop("host-stop"))
	require.Len(t, disconnected, 1)
	assert.Equal(t, "plugin-stop", reasons[0])
	assert.Equal(t, "bot-1", disconnected[0].ID)
}

func TestExternalAdapterStopFallbackDisconnectsBots(t *testing.T) {
	name := uniqueAdapterName("extadapterstop")
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterStart:
				return json.RawMessage(`{"result":"ok","host":[{"id":"e1","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"bot-fallback"}}]}`), nil
			case pluginabi.MethodAdapterStop:
				return json.RawMessage(`{"ok":true}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := pluginhost.NewInMemory(imp)
	defer h.Unload()
	r := &Runtime{logger: discardLogger()}
	r.registerExternalAdapter(pluginhost.PluginInfo{Name: name, Version: "1", Kind: "adapter"}, h)
	def, _ := core.GetAdapterDefinition(name)
	ad, err := def.Create(core.AdapterCreateContext{Config: map[string]any{}, Logger: discardLogger()})
	require.NoError(t, err)

	var disconnected []string
	actx := core.NewAdapterContext(name, core.NewEventBus(discardLogger()), core.NewCapabilityRegistry(), &core.RuntimeHooks{
		Logger: discardLogger(),
		OnBotDisconnected: func(b *core.Bot, reason string) {
			disconnected = append(disconnected, b.ID+":"+reason)
		},
	})
	require.NoError(t, ad.Start(actx))
	require.NoError(t, ad.Stop("host-stop"))
	assert.Equal(t, []string{"bot-fallback:host-stop"}, disconnected,
		"插件未在 adapter.stop 响应中 emit 断开时，宿主应兜底断开已注册 bot")
}

func TestExternalAdapterProtocolErrorsAndAPISendHostArrays(t *testing.T) {
	name := uniqueAdapterName("extadaptererr")
	var apiHostCalls int
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodAdapterValidate:
				return json.RawMessage(`{"error":"missing instances"}`), nil
			case pluginabi.MethodAdapterStart:
				if apiHostCalls == 0 {
					apiHostCalls++
					return json.RawMessage(`{"result":"ok","host":[{"id":"e1","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"bot-api"}}]}`), nil
				}
				return json.RawMessage(`{"error":"start rejected"}`), nil
			case pluginabi.MethodAdapterSend:
				return json.RawMessage(`{"error":"send denied"}`), nil
			case pluginabi.MethodAdapterAPI:
				return json.RawMessage(`{
					"result":{"ok":true},
					"host":[{"id":"e2","method":"adapter.emit","payload":{"action":"log","msg":"api host call"}}]
				}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := pluginhost.NewInMemory(imp)
	defer h.Unload()
	r := &Runtime{logger: discardLogger()}
	r.registerExternalAdapter(pluginhost.PluginInfo{Name: name, Version: "1", Kind: "adapter"}, h)
	def, _ := core.GetAdapterDefinition(name)

	require.Error(t, def.ValidateConfig(map[string]any{}), "adapter.validate 返回 error 应视为校验失败")
	assert.Contains(t, def.ValidateConfig(map[string]any{}).Error(), "missing instances")

	ad, err := def.Create(core.AdapterCreateContext{Config: map[string]any{}, Logger: discardLogger()})
	require.NoError(t, err)
	var connected []*core.Bot
	actx := core.NewAdapterContext(name, core.NewEventBus(discardLogger()), core.NewCapabilityRegistry(), &core.RuntimeHooks{
		Logger:         discardLogger(),
		OnBotConnected: func(b *core.Bot) { connected = append(connected, b) },
	})
	require.NoError(t, ad.Start(actx))
	require.Len(t, connected, 1)
	bot := connected[0]

	_, err = bot.SendMessage(core.MessageTarget{Type: "private", UserID: "u1"}, core.AsMessage("x"))
	require.Error(t, err, "adapter.send 返回 error 应作为发送失败")
	assert.Contains(t, err.Error(), "send denied")

	var out map[string]any
	require.NoError(t, bot.SendAPI("get_status", map[string]any{}, &out),
		"adapter.api 响应中的 host 数组应被处理且 result 被解包")
	assert.Equal(t, true, out["ok"])

	// A second adapter instance on the same handle sees adapter.start error.
	ad2, err := def.Create(core.AdapterCreateContext{Config: map[string]any{}, Logger: discardLogger()})
	require.NoError(t, err)
	err = ad2.Start(core.NewAdapterContext(name, core.NewEventBus(discardLogger()), core.NewCapabilityRegistry(), &core.RuntimeHooks{Logger: discardLogger()}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "start rejected")
}
