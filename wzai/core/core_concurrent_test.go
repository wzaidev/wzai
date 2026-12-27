package core

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEventBusConcurrentDispatchAndRegister 覆盖派发与注册/注销并发时的安全性：
// -race 下必须无数据竞争；
// 常驻处理器必须收到每一次派发（不能丢事件）；
// 并发注册/注销（含会 panic 的处理器）不能让派发崩溃或漏掉事件。
func TestEventBusConcurrentDispatchAndRegister(t *testing.T) {
	bus := NewEventBus(nil)

	// 常驻处理器：整个测试期间始终注册，任何派发都必须送达它。
	var received atomic.Int64
	bus.Register("message", func(*Event) { received.Add(1) }, "stable", 100)

	// 毒丸处理器：始终 panic，用来验证 panic 被隔离、不影响其它处理器。
	bus.Register("message", func(*Event) { panic("boom") }, "poison", 100)

	const (
		dispatchers = 8
		perDispatch = 50
		churners    = 4
		perChurn    = 50
		totalEvents = dispatchers * perDispatch
	)

	var wg sync.WaitGroup

	// 并发派发事件。
	for d := 0; d < dispatchers; d++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perDispatch; i++ {
				bus.Dispatch(&Event{
					Kind:    KindMessage,
					Type:    "message",
					Routes:  []string{"message"},
					Message: AsMessage("hi"),
				})
			}
		}()
	}

	// 并发注册/注销：一部分路由能匹配到派发事件，一部分不能。
	for c := 0; c < churners; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			for i := 0; i < perChurn; i++ {
				route := "message"
				if i%2 == 0 {
					route = fmt.Sprintf("volatile.%d.%d", c, i)
				}
				unreg := bus.Register(route, func(*Event) {}, "churn", 100)
				// 让注册与注销有机会与派发交错。
				runtime.Gosched()
				unreg()
				// 重复注销必须安全。
				unreg()
			}
		}(c)
	}

	wg.Wait()

	assert.Equal(t, int64(totalEvents), received.Load(), "每个派发的事件都必须送达常驻处理器")

	// 并发注册注销全部结束后，注册表里只剩常驻处理器与毒丸处理器。
	stats := bus.Stats()
	assert.Equal(t, 2, stats["handlerCount"], "注销后注册表里应只剩两个常驻处理器")

	// 收尾：并发注册注销结束后新注册的处理器必须立刻可用，不能丢注册。
	var late atomic.Int64
	bus.Register("message", func(*Event) { late.Add(1) }, "late", 100)
	bus.Dispatch(&Event{
		Kind:    KindMessage,
		Type:    "message",
		Routes:  []string{"message"},
		Message: AsMessage("hi"),
	})
	assert.Equal(t, int64(1), late.Load(), "新注册的处理器应收到事件")
	assert.Equal(t, int64(totalEvents+1), received.Load(), "常驻处理器应继续收到事件")
}

// TestWaitManagerConcurrentWaitAndDeliver 覆盖并发等待与投递：
// 多个等待者挂在不同 key 上，投递必须全部送达（不能丢失唤醒、不能挂死），
// 结束后等待者数量必须归零。
func TestWaitManagerConcurrentWaitAndDeliver(t *testing.T) {
	w := NewWaitManager()

	const waiters = 32
	results := make(chan *Event, waiters)

	// 等待者使用的 key 与 Deliver 的查找规则一致（adapter:bot:user）。
	key := func(i int) string { return fmt.Sprintf("test:bot1:u%d", i) }

	var wg sync.WaitGroup
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// 超时设为 5s：万一发生丢失唤醒，等待者会返回 nil，
			// 测试会明确失败而不是一直挂住。
			results <- w.WaitFor(key(i), WaitOptions{Timeout: 5 * time.Second})
		}(i)
	}

	// 等待全部等待者注册完成，再开始投递，避免投递早于注册。
	require.Eventually(t, func() bool { return w.Count() == waiters }, 5*time.Second, 5*time.Millisecond,
		"全部等待者应已注册")

	// 并发投递到各个等待者。
	var dwg sync.WaitGroup
	for i := 0; i < waiters; i++ {
		dwg.Add(1)
		go func(i int) {
			defer dwg.Done()
			w.Deliver(&Event{
				Kind:        KindMessage,
				Type:        "message.private",
				Adapter:     "test",
				BotID:       "bot1",
				MessageType: "private",
				UserID:      fmt.Sprintf("u%d", i),
				Message:     AsMessage("payload"),
			})
		}(i)
	}
	dwg.Wait()

	// 所有等待者都必须在超时前返回。
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("等待者未全部返回（存在丢失唤醒或死锁）")
	}

	close(results)
	got := 0
	for ev := range results {
		require.NotNil(t, ev, "等待者不应收到 nil（丢失唤醒）")
		require.Equal(t, "payload", ev.Message.Text(), "等待者应收到投递的事件")
		got++
	}
	assert.Equal(t, waiters, got, "所有等待者都应收到事件")
	assert.Equal(t, 0, w.Count(), "投递结束后等待者数量应归零")
}
