package core

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeGateway 记录停止次数，用于验证不会重复 Stop。
type fakeGateway struct {
	mu         sync.Mutex
	startCalls int
	stopCalls  int
}

func (g *fakeGateway) Name() string { return "fake-gateway" }

func (g *fakeGateway) Start() error {
	g.mu.Lock()
	g.startCalls++
	g.mu.Unlock()
	return nil
}

func (g *fakeGateway) Stop(reason string) error {
	g.mu.Lock()
	g.stopCalls++
	g.mu.Unlock()
	return nil
}

func (g *fakeGateway) stops() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stopCalls
}

// fakeResource 记录释放次数，用于验证不会重复 Dispose。
type fakeResource struct {
	mu           sync.Mutex
	disposeCalls int
}

func (r *fakeResource) Name() string { return "fake-resource" }

func (r *fakeResource) Dispose(reason string) error {
	r.mu.Lock()
	r.disposeCalls++
	r.mu.Unlock()
	return nil
}

func (r *fakeResource) disposes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.disposeCalls
}

// TestCapabilityRegistryUnregisterKeepsNewerHandler 覆盖重复注册后旧注销函数
// 不应删除新处理器。
func TestCapabilityRegistryUnregisterKeepsNewerHandler(t *testing.T) {
	r := NewCapabilityRegistry()
	cap := DefineCapability("test.cap", 1)
	target := CapabilityTarget{Adapter: "test", BotID: "bot1"}

	unsubFirst := r.Register(cap, target, func(any) (any, error) { return "first", nil })
	unsubSecond := r.Register(cap, target, func(any) (any, error) { return "second", nil })

	unsubFirst()
	out, err := r.Invoke(target, cap, nil)
	require.NoError(t, err)
	assert.Equal(t, "second", out, "注销旧注册不应删除新处理器")

	unsubSecond()
	_, err = r.Invoke(target, cap, nil)
	require.Error(t, err, "全部注销后不应再能调用")
	assert.False(t, r.Has(target, cap.Name))
}

// TestAdapterContextCleanupStopsOnce 覆盖 Cleanup 与注销函数不会重复停止资源。
func TestAdapterContextCleanupStopsOnce(t *testing.T) {
	actx := NewAdapterContext("test", NewEventBus(nil), NewCapabilityRegistry(), nil)
	gw := &fakeGateway{}
	res := &fakeResource{}

	unregGateway := actx.RegisterGateway(gw)
	unregResource := actx.RegisterResource(res)
	actx.WaitForStarts()

	actx.Cleanup()
	assert.Equal(t, 1, gw.stops(), "网关只应停止一次")
	assert.Equal(t, 1, res.disposes(), "资源只应释放一次")

	// 适配器常见的写法是 Cleanup 之后再调用注销函数，不应重复停止。
	unregGateway()
	unregResource()
	actx.Cleanup()
	assert.Equal(t, 1, gw.stops(), "网关不应被重复停止")
	assert.Equal(t, 1, res.disposes(), "资源不应被重复释放")
}

// TestAdapterContextNilBusDoesNotPanic 覆盖缺少事件总线/能力注册表时的安全性。
func TestAdapterContextNilBusDoesNotPanic(t *testing.T) {
	actx := NewAdapterContext("test", nil, nil, nil)

	require.NotPanics(t, func() {
		actx.Dispatch(&Event{Kind: KindMessage, Type: "message", Message: AsMessage("hi")})
		actx.DispatchRaw(&Event{Kind: KindMessage, Type: "message", Message: AsMessage("hi")})
		actx.Dispatch(nil)
	})
	require.NotPanics(t, func() {
		unsub := actx.Listen("message", func(*Event) {})
		unsub()
		unregCap := actx.RegisterCapability(DefineCapability("x", 1), CapabilityTarget{}, func(any) (any, error) { return nil, nil })
		unregCap()
	})
}

// TestAdapterContextRegisterBotNil 覆盖注册空机器人不会把 nil 传给钩子。
func TestAdapterContextRegisterBotNil(t *testing.T) {
	var connected int
	actx := NewAdapterContext("test", NewEventBus(nil), NewCapabilityRegistry(), &RuntimeHooks{
		OnBotConnected: func(b *Bot) {
			connected++
			assert.NotNil(t, b, "连接钩子不应收到 nil 机器人")
		},
	})
	unreg := actx.RegisterBot(nil)
	require.NotPanics(t, func() { unreg() })
	assert.Equal(t, 0, connected, "空机器人不应触发连接钩子")
}

// TestEventBusIgnoresNilHandler 覆盖注册空处理器不会在派发时 panic。
func TestEventBusIgnoresNilHandler(t *testing.T) {
	bus := NewEventBus(nil)
	require.NotPanics(t, func() {
		unsub := bus.Register("message", nil, "test", 100)
		unsub()
		bus.DispatchDirect(&Event{Type: "message", Routes: []string{"message"}})
	})
	stats := bus.Stats()
	assert.Equal(t, 0, stats["handlerCount"])
}

// TestMiddlewarePanicDoesNotDropEvent 覆盖中间件 panic 时事件仍能派发。
func TestMiddlewarePanicDoesNotDropEvent(t *testing.T) {
	bus := NewEventBus(nil)
	bus.Use(func(*Event, Next) { panic("boom") }, "broken", false)
	hits := 0
	bus.Register("message", func(*Event) { hits++ }, "test", 100)

	require.NotPanics(t, func() {
		bus.Dispatch(&Event{Kind: KindMessage, Type: "message", Routes: []string{"message"}})
	})
	assert.Equal(t, 1, hits, "中间件 panic 不应吞掉事件")
}

// TestMiddlewareNextTwiceDispatchesOnce 覆盖 next 被重复调用时事件只派发一次。
func TestMiddlewareNextTwiceDispatchesOnce(t *testing.T) {
	bus := NewEventBus(nil)
	bus.Use(func(_ *Event, next Next) {
		next()
		next()
	}, "double", false)
	hits := 0
	bus.Register("message", func(*Event) { hits++ }, "test", 100)

	bus.Dispatch(&Event{Kind: KindMessage, Type: "message", Routes: []string{"message"}})
	assert.Equal(t, 1, hits, "next 重复调用不应导致重复派发")
}

// TestCorrelatorNilEvent 覆盖去重器收到空事件时的安全性。
func TestCorrelatorNilEvent(t *testing.T) {
	c := NewCorrelator()
	assert.NotPanics(t, func() {
		assert.False(t, c.Observe(nil))
		adapters, bots := c.Participants(nil)
		assert.Nil(t, adapters)
		assert.Nil(t, bots)
	})
}

// TestMessageNilSafety 覆盖空消息与 typed-nil 的安全性。
func TestMessageNilSafety(t *testing.T) {
	var m *Message
	require.NotPanics(t, func() {
		assert.Equal(t, "", m.Text())
		assert.Equal(t, "", m.String())
		assert.Equal(t, "", m.QuoteID())
		assert.False(t, m.HasType("text"))
		assert.Nil(t, m.AtOf())
		assert.Nil(t, m.FilterByType("text"))
	})

	assert.NotNil(t, AsMessage(m), "typed-nil 消息应转成空消息")
}

// TestReplyDoesNotMutateCallerMessage 覆盖引用回复不会改写调用方的消息对象。
func TestReplyDoesNotMutateCallerMessage(t *testing.T) {
	bot := &Bot{
		ID: "bot1",
		SendMessage: func(MessageTarget, *Message) (*SentMessage, error) {
			return &SentMessage{MessageID: "s1"}, nil
		},
	}
	e := &Event{
		Kind:        KindMessage,
		Type:        "message.group",
		MessageType: "group",
		GroupID:     "9000",
		UserID:      "42",
		MessageID:   "m1",
		Bot:         bot,
		Message:     AsMessage("hi"),
	}
	msg := AsMessage("pong")
	_, err := e.Reply(msg, true)
	require.NoError(t, err)
	assert.Equal(t, "", msg.QuoteID(), "引用回复不应修改调用方持有的消息")
	assert.Equal(t, "pong", msg.Text())
}

// TestStoreReportsBrokenFile 覆盖损坏/不可读的存储文件不再被静默吞掉。
func TestStoreReportsBrokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "broken.json")
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o644))

	s, err := NewStore(path, map[string]any{"count": 0})
	require.Error(t, err, "损坏的存储文件必须返回错误")
	assert.Nil(t, s)

	good := filepath.Join(dir, "good.json")
	require.NoError(t, os.WriteFile(good, []byte(`{"count": 7}`), 0o644))
	s, err = NewStore(good, map[string]any{"count": 0})
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, float64(7), s.Get("count"), "磁盘上的值应覆盖默认值")
}

// TestMatchNilEventAndMessageFallback 覆盖 Match 的空事件保护与正文兜底。
func TestMatchNilEventAndMessageFallback(t *testing.T) {
	ok, out := Match(nil, false, MatchRule{Pattern: "hello", Value: "hi"})
	assert.False(t, ok)
	assert.Nil(t, out)

	// RawMessage 为空时使用消息正文匹配。
	e := &Event{Kind: KindMessage, Type: "message.private", Message: AsMessage("hello")}
	ok, out = Match(e, false, MatchRule{Pattern: "hello", Value: "hi"})
	assert.True(t, ok)
	assert.Equal(t, "hi", out)
}

// TestCommandManagerWithoutPermission 覆盖未初始化权限对象时不会 panic。
func TestCommandManagerWithoutPermission(t *testing.T) {
	m := &CommandManager{}
	called := false
	m.Register("demo", &Command{Name: "ping", Handler: func(*CommandContext) { called = true }})
	require.NotPanics(t, func() {
		assert.True(t, m.Dispatch(suiteEvent(".ping", "1")))
	})
	assert.True(t, called, "没有权限对象时应放行命令")
}

// TestWaitManagerDeliverNilEvent 覆盖等待器收到空事件时的安全性。
func TestWaitManagerDeliverNilEvent(t *testing.T) {
	w := NewWaitManager()
	assert.NotPanics(t, func() {
		assert.False(t, w.Deliver(nil))
	})
}
