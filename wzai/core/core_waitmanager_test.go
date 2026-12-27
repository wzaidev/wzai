package core

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// waitManagerEvent 构造一个私聊事件，用来作为等待者的投递载荷。
func waitManagerEvent(userID, text string) *Event {
	return &Event{
		Kind:        KindMessage,
		Type:        "message.private",
		Adapter:     "test",
		BotID:       "bot1",
		MessageType: "private",
		UserID:      userID,
		MessageID:   "msg-" + userID,
		Message:     AsMessage(text),
	}
}

// correlatorEvent 构造一条用于去重窗口测试的消息事件。
func correlatorEvent(messageID, text string) *Event {
	return &Event{
		Kind:        KindMessage,
		Type:        "message.group",
		Adapter:     "adapter-a",
		BotID:       "bot1",
		MessageType: "group",
		GroupID:     "g1",
		UserID:      "u1",
		MessageID:   messageID,
		Message:     AsMessage(text),
	}
}

// TestWaitManagerDeliverAndCancel 覆盖等待者的投递、取消与重复注册行为。
func TestWaitManagerDeliverAndCancel(t *testing.T) {
	t.Run("投递唤醒等待者", func(t *testing.T) {
		w := NewWaitManager()
		ev := waitManagerEvent("u1", "payload")
		got := make(chan *Event, 1)
		go func() { got <- w.WaitFor(ev.UserSessionID(), WaitOptions{Timeout: 2 * time.Second}) }()
		require.Eventually(t, func() bool { return w.Count() == 1 }, time.Second, 5*time.Millisecond,
			"等待者应已注册")

		require.True(t, w.Deliver(ev), "投递应被等待者消费")
		select {
		case e := <-got:
			require.NotNil(t, e, "等待者应收到投递的事件")
			assert.Equal(t, "payload", e.Message.Text())
		case <-time.After(2 * time.Second):
			t.Fatal("等待者未收到投递的事件")
		}
		assert.Equal(t, 0, w.Count(), "投递后等待者应被移除")
	})

	t.Run("CancelAll 解除全部等待者", func(t *testing.T) {
		w := NewWaitManager()
		const n = 5
		var wg sync.WaitGroup
		results := make(chan *Event, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results <- w.WaitFor(fmt.Sprintf("key-%d", i), WaitOptions{Timeout: 10 * time.Second})
			}(i)
		}
		require.Eventually(t, func() bool { return w.Count() == n }, time.Second, 5*time.Millisecond,
			"全部等待者应已注册")

		w.CancelAll()

		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("CancelAll 之后仍有等待者未返回")
		}
		close(results)
		for e := range results {
			assert.Nil(t, e, "被取消的等待者应返回 nil")
		}
		assert.Equal(t, 0, w.Count(), "取消后不应残留等待者")
	})

	t.Run("投递已取消的等待者", func(t *testing.T) {
		w := NewWaitManager()
		ev := waitManagerEvent("u2", "payload")
		key := ev.UserSessionID()
		got := make(chan *Event, 1)
		go func() { got <- w.WaitFor(key, WaitOptions{Timeout: 5 * time.Second}) }()
		require.Eventually(t, func() bool { return w.Count() == 1 }, time.Second, 5*time.Millisecond,
			"等待者应已注册")

		w.Cancel(key)
		select {
		case e := <-got:
			assert.Nil(t, e, "取消后等待者应返回 nil")
		case <-time.After(2 * time.Second):
			t.Fatal("取消后等待者未返回")
		}

		// 等待者已经注销，再投递不应 panic，也不应被消费。
		require.NotPanics(t, func() {
			assert.False(t, w.Deliver(ev), "投递已取消的等待者应返回 false")
		})
		assert.Equal(t, 0, w.Count())
	})

	t.Run("重复注册同一个 key", func(t *testing.T) {
		w := NewWaitManager()
		ev := waitManagerEvent("u3", "payload")
		key := ev.UserSessionID()

		first := make(chan *Event, 1)
		second := make(chan *Event, 1)
		go func() { first <- w.WaitFor(key, WaitOptions{Timeout: 5 * time.Second}) }()
		require.Eventually(t, func() bool { return w.Count() == 1 }, time.Second, 5*time.Millisecond,
			"第一个等待者应已注册")

		go func() { second <- w.WaitFor(key, WaitOptions{Timeout: 5 * time.Second}) }()

		// 代码的实际语义：同一个 key 再次注册时，新提示取代旧提示，
		// 旧等待者立刻返回 nil，新等待者接管该 key。
		select {
		case e := <-first:
			assert.Nil(t, e, "被取代的旧等待者应返回 nil")
		case <-time.After(2 * time.Second):
			t.Fatal("旧等待者未被新提示取代")
		}
		require.Eventually(t, func() bool { return w.Count() == 1 }, time.Second, 5*time.Millisecond,
			"注册表里应只剩下新的等待者")

		require.True(t, w.Deliver(ev), "事件应投递给新的等待者")
		select {
		case e := <-second:
			require.NotNil(t, e, "新的等待者应收到事件")
			assert.Equal(t, "payload", e.Message.Text())
		case <-time.After(2 * time.Second):
			t.Fatal("新的等待者未收到事件")
		}
		assert.Equal(t, 0, w.Count())
	})
}

// TestCorrelatorDedupWindow 覆盖去重窗口的行为。
func TestCorrelatorDedupWindow(t *testing.T) {
	t.Run("窗口内同一事件只放行一次", func(t *testing.T) {
		c := NewCorrelator()
		c.SetWindows(500*time.Millisecond, 500*time.Millisecond)

		primary := correlatorEvent("m1", "同一条消息")
		// 另一个账号镜像过来的同一条消息（message_id 与正文一致）。
		mirror := correlatorEvent("m1", "同一条消息")
		mirror.Adapter = "adapter-b"
		mirror.BotID = "bot2"

		assert.False(t, c.Observe(primary), "首次出现应放行")
		assert.True(t, c.Observe(mirror), "窗口内来自其他账号的镜像应被去重")

		stats := c.Stats()
		assert.Equal(t, 2, stats.Observed)
		assert.Equal(t, 1, stats.Duplicate, "只应产生一次重复")

		// 同一账号重复发送同样的正文不算重复（用户可能真的发了两遍）。
		same := correlatorEvent("m2", "同一条消息")
		assert.False(t, c.Observe(same), "同一账号的重复正文不应被去重")
	})

	t.Run("窗口过期后同一事件重新放行", func(t *testing.T) {
		c := NewCorrelator()
		c.SetWindows(20*time.Millisecond, 20*time.Millisecond)

		primary := correlatorEvent("m3", "过期测试")
		mirror := correlatorEvent("m3", "过期测试")
		mirror.Adapter = "adapter-b"
		mirror.BotID = "bot2"

		require.False(t, c.Observe(primary))
		require.True(t, c.Observe(mirror))

		time.Sleep(40 * time.Millisecond)

		// 过期清理是批量触发的（每 128 次插入清理一次），用填充事件触发清理。
		for i := 0; i < 130; i++ {
			filler := correlatorEvent(fmt.Sprintf("filler-%d", i), fmt.Sprintf("填充内容-%d", i))
			c.Observe(filler)
		}

		assert.False(t, c.Observe(primary), "窗口过期后同一事件应重新放行")
	})

	t.Run("不同 id 的事件都放行", func(t *testing.T) {
		c := NewCorrelator()
		c.SetWindows(time.Second, time.Second)

		assert.False(t, c.Observe(correlatorEvent("m4", "第一条消息")))
		assert.False(t, c.Observe(correlatorEvent("m5", "第二条消息")))
		assert.Equal(t, 0, c.Stats().Duplicate, "不同事件不应产生重复")
	})

	t.Run("空事件不 panic", func(t *testing.T) {
		c := NewCorrelator()
		require.NotPanics(t, func() {
			assert.False(t, c.Observe(nil), "空事件不应被判为重复")
		})
	})
}
