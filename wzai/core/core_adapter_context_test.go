package core

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAdapterContextRoutesOnlyToItsOwnAdapter 覆盖多适配器隔离：
// 适配器 A 派发的事件不能命中适配器 B 的处理器（反之亦然），
// 回复也必须走事件自身所属的适配器的机器人。
func TestAdapterContextRoutesOnlyToItsOwnAdapter(t *testing.T) {
	bus := NewEventBus(nil)
	caps := NewCapabilityRegistry()
	actxA := NewAdapterContext("adapter-a", bus, caps, nil)
	actxB := NewAdapterContext("adapter-b", bus, caps, nil)

	var aHits, bHits, sharedHits atomic.Int64
	// 各适配器只监听自己命名空间下的路由（BuildRoutes 会带上适配器前缀）。
	actxA.Listen("adapter-a:message.group", func(*Event) { aHits.Add(1) })
	actxB.Listen("adapter-b:message.group", func(*Event) { bHits.Add(1) })
	// 不带适配器前缀的共享路由按设计会收到所有适配器的事件。
	bus.Register("message.group", func(*Event) { sharedHits.Add(1) }, "shared", 100)

	var sentA, sentB atomic.Int64
	botA := &Bot{ID: "bot-a", Adapter: "adapter-a", SendMessage: func(MessageTarget, *Message) (*SentMessage, error) {
		sentA.Add(1)
		return &SentMessage{MessageID: "a"}, nil
	}}
	botB := &Bot{ID: "bot-b", Adapter: "adapter-b", SendMessage: func(MessageTarget, *Message) (*SentMessage, error) {
		sentB.Add(1)
		return &SentMessage{MessageID: "b"}, nil
	}}
	actxA.RegisterBot(botA)
	actxB.RegisterBot(botB)

	newEvent := func(adapter string, bot *Bot) *Event {
		return &Event{
			Kind:        KindMessage,
			Type:        "message.group",
			Routes:      BuildRoutes(adapter, "message", "group"),
			Adapter:     adapter,
			BotID:       bot.ID,
			Bot:         bot,
			MessageType: "group",
			GroupID:     "9000",
			UserID:      "u1",
			Message:     AsMessage("hi"),
		}
	}

	// 适配器 A 派发：只应命中 A 的处理器与共享路由。
	evA := newEvent("adapter-a", botA)
	actxA.Dispatch(evA)
	assert.Equal(t, int64(1), aHits.Load(), "A 的处理器应收到 A 的事件")
	assert.Equal(t, int64(0), bHits.Load(), "B 的处理器不应收到 A 的事件")
	assert.Equal(t, int64(1), sharedHits.Load(), "共享路由应收到所有适配器的事件")

	// 回复必须走事件自身的机器人。
	_, err := evA.Reply("pong", false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), sentA.Load(), "回复应通过 A 的机器人发送")
	assert.Equal(t, int64(0), sentB.Load(), "不应通过 B 的机器人发送")

	// 反向：适配器 B 派发。
	evB := newEvent("adapter-b", botB)
	actxB.Dispatch(evB)
	assert.Equal(t, int64(1), aHits.Load(), "A 的处理器不应收到 B 的事件")
	assert.Equal(t, int64(1), bHits.Load(), "B 的处理器应收到 B 的事件")
	assert.Equal(t, int64(2), sharedHits.Load(), "共享路由应继续收到事件")

	_, err = evB.Reply("pong", false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), sentA.Load(), "A 的机器人不应收到 B 的事件的回复")
	assert.Equal(t, int64(1), sentB.Load(), "回复应通过 B 的机器人发送")
}

// TestAdapterContextUnregisterStopsDelivery 覆盖机器人注销后的投递行为：
// 注销后该账号的事件不再投递、也不再通过它发送消息，且不会 panic；
// 同一账号重新注册后恢复投递。
func TestAdapterContextUnregisterStopsDelivery(t *testing.T) {
	bus := NewEventBus(nil)
	var disconnects atomic.Int64
	actx := NewAdapterContext("adapter-a", bus, NewCapabilityRegistry(), &RuntimeHooks{
		OnBotDisconnected: func(*Bot, string) { disconnects.Add(1) },
	})

	var hits atomic.Int64
	actx.Listen("message.group", func(*Event) { hits.Add(1) })

	var sends atomic.Int64
	bot := &Bot{ID: "bot-a", Adapter: "adapter-a", SendMessage: func(MessageTarget, *Message) (*SentMessage, error) {
		sends.Add(1)
		return &SentMessage{MessageID: "1"}, nil
	}}
	unreg := actx.RegisterBot(bot)

	newEvent := func() *Event {
		return &Event{
			Kind:        KindMessage,
			Type:        "message.group",
			Routes:      BuildRoutes("adapter-a", "message", "group"),
			Adapter:     "adapter-a",
			BotID:       bot.ID,
			Bot:         bot,
			MessageType: "group",
			GroupID:     "9000",
			UserID:      "u1",
			Message:     AsMessage("hi"),
		}
	}

	// 注册期间：事件正常投递，回复正常发送。
	ev := newEvent()
	actx.Dispatch(ev)
	require.Equal(t, int64(1), hits.Load(), "注册期间事件应被投递")
	_, err := ev.Reply("pong", false)
	require.NoError(t, err)
	require.Equal(t, int64(1), sends.Load(), "注册期间回复应发送成功")

	// 注销机器人：断线通知只发一次，自回声归属被清除。
	unreg()
	assert.Equal(t, int64(1), disconnects.Load(), "断线通知应只触发一次")
	assert.False(t, actx.IsSelf(bot.ID), "注销后该账号不再属于本适配器")

	// 注销之后：该账号的事件不再投递，也不会 panic。
	require.NotPanics(t, func() {
		actx.Dispatch(newEvent())
		actx.Dispatch(newEvent())
	})
	assert.Equal(t, int64(1), hits.Load(), "注销后不应再投递该账号的事件")

	// 已经派发出去的事件也不能再通过失效的机器人回复。
	_, err = ev.Reply("pong", false)
	require.Error(t, err, "注销后回复应返回错误")
	assert.True(t, errors.Is(err, ErrNoBot), "应返回 ErrNoBot，实际: %v", err)
	assert.Equal(t, int64(1), sends.Load(), "注销后不应再通过该机器人发送消息")

	// 重复注销必须安全。
	require.NotPanics(t, func() { unreg() })
	assert.Equal(t, int64(1), disconnects.Load(), "重复注销不应重复通知")

	// 同一账号重新连接后恢复投递。
	actx.RegisterBot(bot)
	actx.Dispatch(newEvent())
	assert.Equal(t, int64(2), hits.Load(), "重新注册后应恢复投递")
}
