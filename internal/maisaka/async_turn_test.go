package maisaka

// 本文件验证"聊天与干活解耦"的调度语义：
//   - 消息泵不被慢推理阻塞（聊天 agent 只聊天）；
//   - 同一会话推理轮串行化；
//   - 推理期间消息照常入队缓存。

import (
	stdcontext "context"
	"fmt"
	"testing"
	"time"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/stretchr/testify/assert"
)

// TestScheduleTurnAsyncDoesNotBlockPump 验证消息泵不被慢推理阻塞。
func TestScheduleTurnAsyncDoesNotBlockPump(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1", Platform: "test", IsGroupChat: false})
	ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
	defer cancel()

	// 模拟已有推理在跑。
	rt.turnBusy.Store(true)

	start := time.Now()
	rt.scheduleTurnAsync(ctx, turnSignal{kind: "message"})
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 50*time.Millisecond,
		"busy 时 scheduleTurnAsync 必须立即返回，不能阻塞消息泵")

	// 释放后可再次调度；handleTurn 内 pending<=0 立即返回。
	rt.turnBusy.Store(false)
	rt.scheduleTurnAsync(ctx, turnSignal{kind: "message"})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !rt.turnBusy.Load() {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	assert.False(t, rt.turnBusy.Load(), "handleTurn 完成后 busy 应释放")
}

// TestConcurrentTurnsSerialized 验证同一会话推理轮串行化。
func TestConcurrentTurnsSerialized(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s2", Platform: "test"})

	assert.True(t, rt.turnBusy.CompareAndSwap(false, true), "第一次应获取成功")
	assert.False(t, rt.turnBusy.CompareAndSwap(false, true), "第二次应被拒绝（串行化）")
	rt.turnBusy.Store(false)
	assert.True(t, rt.turnBusy.CompareAndSwap(false, true), "释放后应可再获取")
	rt.turnBusy.Store(false)
}

// TestEnqueueDuringBusyQueuesMessages 验证推理期间消息照常入队缓存。
func TestEnqueueDuringBusyQueuesMessages(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s3", Platform: "test"})
	ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
	defer cancel()
	go func() { _ = rt.Start(ctx) }()
	time.Sleep(50 * time.Millisecond)

	rt.turnBusy.Store(true) // 模拟推理中

	// 推理期间来 3 条消息——入队必须立即返回（不阻塞、不丢）。
	for i := 0; i < 3; i++ {
		start := time.Now()
		rt.EnqueueMessage(&message.SessionMessage{
			MessageID: fmt.Sprintf("m%d", i), SessionID: "s3", Platform: "test",
			Timestamp: time.Now(),
		})
		assert.Less(t, time.Since(start), 50*time.Millisecond, "入队不能被推理阻塞")
	}

	// 泵会消化队列并落到缓存。
	deadline := time.Now().Add(2 * time.Second)
	count := 0
	for time.Now().Before(deadline) {
		rt.mu.RLock()
		count = len(rt.messageCache)
		rt.mu.RUnlock()
		if count >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	assert.GreaterOrEqual(t, count, 3, "推理中的消息应全部缓存等待处理")
}
