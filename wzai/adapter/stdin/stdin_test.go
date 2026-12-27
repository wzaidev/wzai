package adapterstdin

// 控制台适配器的单元测试（stdin.go）。
//
// 关键不变量：
//   - 一行输入被派发成一条消息事件；
//   - EOF 时干净退出（不挂起、不 panic）；
//   - 超长行被**整行丢弃**（内存有界），且不会被当成 EOF；
//   - Stop 幂等，且 Stop 之后不再派发任何事件；
//   - 单行处理里的 panic 不会带崩进程。

import (
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/core"
)

// newActx 造一个带总线与能力注册表的适配器上下文。
func newActx() *core.AdapterContext {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return core.NewAdapterContext("stdin", core.NewEventBus(log), core.NewCapabilityRegistry(), nil)
}

// collector 收集总线上的消息事件。
type collector struct {
	mu     sync.Mutex
	events []*core.Event
}

func (c *collector) handler() core.Handler {
	return func(e *core.Event) {
		c.mu.Lock()
		c.events = append(c.events, e)
		c.mu.Unlock()
	}
}

func (c *collector) snapshot() []*core.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*core.Event, len(c.events))
	copy(out, c.events)
	return out
}

func (c *collector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.events)
}

// newAdapter 造一个使用指定输入的适配器。
func newAdapter(input string, maxLine int) *stdinAdapter {
	return &stdinAdapter{
		cfg:          InstanceConfig{Nickname: "console", SelfID: "stdin"},
		in:           strings.NewReader(input),
		maxLineBytes: maxLine,
	}
}

// waitStopped 等待适配器退出运行态。
func waitStopped(t *testing.T, a *stdinAdapter, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		running := a.running
		a.mu.Unlock()
		if !running {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

// TestLineIsDispatchedAsMessage 验证一行输入被派发成消息事件。
func TestLineIsDispatchedAsMessage(t *testing.T) {
	actx := newActx()
	c := &collector{}
	unsub := actx.Listen("message", c.handler())
	defer unsub()

	a := newAdapter("你好\n", 1024)
	require.NoError(t, a.Start(actx))
	defer func() { _ = a.Stop("test") }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && c.count() == 0 {
		time.Sleep(2 * time.Millisecond)
	}
	events := c.snapshot()
	require.Len(t, events, 1, "应派发出一条消息事件")
	assert.Equal(t, core.KindMessage, events[0].Kind)
	assert.Equal(t, "private", events[0].MessageType)
	assert.Equal(t, "stdin", events[0].UserID)
	require.NotNil(t, events[0].Message)
	assert.Contains(t, events[0].Message.Text(), "你好")
}

// TestEmptyLinesAreIgnored 验证空行不产生事件。
func TestEmptyLinesAreIgnored(t *testing.T) {
	actx := newActx()
	c := &collector{}
	unsub := actx.Listen("message", c.handler())
	defer unsub()

	a := newAdapter("\n   \n\t\n", 1024)
	require.NoError(t, a.Start(actx))
	defer func() { _ = a.Stop("test") }()

	assert.True(t, waitStopped(t, a, 3*time.Second), "EOF 后应退出运行态")
	assert.Equal(t, 0, c.count(), "空行不应派发事件")
}

// TestEOFStopsAdapter 验证 EOF 时干净退出。
func TestEOFStopsAdapter(t *testing.T) {
	actx := newActx()
	a := newAdapter("一行\n", 1024)
	require.NoError(t, a.Start(actx))

	assert.True(t, waitStopped(t, a, 3*time.Second), "EOF 后适配器应退出运行态")
	// 再次 Stop 不应报错。
	assert.NoError(t, a.Stop("test"))
}

// TestStopIsIdempotent 验证 Stop 可重复调用。
func TestStopIsIdempotent(t *testing.T) {
	actx := newActx()
	a := newAdapter("x\n", 1024)
	require.NoError(t, a.Start(actx))

	assert.NoError(t, a.Stop("first"))
	assert.NoError(t, a.Stop("second"))
	assert.NoError(t, a.Stop("third"))
}

// TestStopBeforeStart 验证没启动就 Stop 不报错也不阻塞。
func TestStopBeforeStart(t *testing.T) {
	a := newAdapter("x\n", 1024)
	done := make(chan error, 1)
	go func() { done <- a.Stop("test") }()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("未启动的适配器 Stop 不应阻塞")
	}
}

// TestStartTwiceFails 验证重复启动被拒绝。
func TestStartTwiceFails(t *testing.T) {
	actx := newActx()
	a := newAdapter("x\n", 1024)
	require.NoError(t, a.Start(actx))
	defer func() { _ = a.Stop("test") }()

	assert.Error(t, a.Start(actx), "重复启动应报错")
}

// TestStartWithoutContext 验证缺少上下文时报错而不是 panic。
func TestStartWithoutContext(t *testing.T) {
	a := newAdapter("x\n", 1024)
	assert.Error(t, a.Start(nil))
}

// TestOversizedLineIsDiscarded 验证超长行被整行丢弃。
//
// 这一行既不能被派发（内存有界），也不能被当成 EOF（否则会误关整机）。
func TestOversizedLineIsDiscarded(t *testing.T) {
	actx := newActx()
	c := &collector{}
	unsub := actx.Listen("message", c.handler())
	defer unsub()

	// 上限 8 字节，这一行 10 字节。
	a := newAdapter("0123456789\n", 8)
	require.NoError(t, a.Start(actx))
	defer func() { _ = a.Stop("test") }()

	assert.True(t, waitStopped(t, a, 3*time.Second), "超长行之后仍应正常读到 EOF")
	assert.Equal(t, 0, c.count(), "超长行不应被派发")
}

// TestNormalLineAfterOversizedStillWorks 验证超长行之后的正常行仍能处理。
func TestNormalLineAfterOversizedStillWorks(t *testing.T) {
	actx := newActx()
	c := &collector{}
	unsub := actx.Listen("message", c.handler())
	defer unsub()

	// 上限 16 字节：第一行 17 字节被丢弃，第二行 4 字节应正常处理。
	// （注意按**字节**算长度：中文一个字就是 3 个 UTF-8 字节。）
	a := newAdapter("0123456789ABCDEF\n短\n", 16)
	require.NoError(t, a.Start(actx))
	defer func() { _ = a.Stop("test") }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && c.count() == 0 {
		time.Sleep(2 * time.Millisecond)
	}
	events := c.snapshot()
	require.Len(t, events, 1)
	assert.Contains(t, events[0].Message.Text(), "短")
}

// TestSelfIDDefaults 验证未配置 self_id 时回退到 "stdin"。
func TestSelfIDDefaults(t *testing.T) {
	a := &stdinAdapter{cfg: InstanceConfig{}}
	assert.Equal(t, "stdin", a.selfID())
	a.cfg.SelfID = "  "
	assert.Equal(t, "stdin", a.selfID(), "空白 self_id 应回退")
	a.cfg.SelfID = "console-1"
	assert.Equal(t, "console-1", a.selfID())
}

// TestLineLimitDefault 验证未设置上限时使用默认上限。
func TestLineLimitDefault(t *testing.T) {
	a := &stdinAdapter{}
	assert.Equal(t, defaultMaxLineBytes, a.lineLimit())
	a.maxLineBytes = 128
	assert.Equal(t, 128, a.lineLimit())
}
