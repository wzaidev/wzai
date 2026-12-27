package maisaka

// 运行时的**崩溃级**加固测试。
//
// 两条保证（都来自 brief 第 7 条"任何 panic-prone 代码"）：
//   - **推理轮 panic 不得终止进程**：推理跑在独立 goroutine 里，
//     未捕获的 panic 会直接杀掉整个 bot；一轮出错不该带走整个会话；
//   - **EnqueueMessage 真的非阻塞**：运行时没启动时没人消费队列，
//     阻塞发送会让调用方（消息接收回调）永久卡死。

import (
	stdcontext "context"
	"fmt"
	"testing"
	"time"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReasoningTurnPanicDoesNotKillProcess 验证推理轮 panic 被隔离。
//
// 做法：让调度器判定"该回复"（私聊不设动态门控，一定会触发），
// 再把推理引擎换成 runtime 为 nil 的桩——RunCycle 第一步就会
// nil 解引用 panic。
//
// 如果没有 recover，这个 panic 会一路冲出 goroutine，
// **直接终止整个测试进程**（整个 go test 崩掉，而不是某个用例失败）。
// 能跑到后面的断言，就说明 panic 被隔离了。
func TestReasoningTurnPanicDoesNotKillProcess(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "panic-s1", Platform: "test", IsGroupChat: false})
	ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
	defer cancel()

	// 塞一条消息，让 pending>0，推理轮会真正跑起来。
	rt.mu.Lock()
	rt.messageCache = append(rt.messageCache, &message.SessionMessage{
		MessageID: "m1",
		SessionID: "panic-s1",
		Platform:  "test",
		Timestamp: time.Now(),
	})
	rt.mu.Unlock()

	// 非 nil 的模型管理器（runReasoningCycle 在 llm==nil 时会提前返回，
	// 那样就走到不了 panic 点）。
	rt.llm = llm.NewManager(&config.ModelConfig{})
	// runtime 为 nil 的推理引擎：RunCycle 里 e.runtime.mu.Lock() 会 panic。
	rt.reasoningEngine = &ReasoningEngine{runtime: nil}

	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.scheduleTurnAsync(ctx, turnSignal{kind: "message"})
		// 等待推理轮结束（busy 释放）。
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if !rt.turnBusy.Load() {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("推理轮未在有界时间内结束（可能挂住）")
	}

	// panic 后 busy 必须被释放，否则会话会被永久卡在"忙"状态。
	assert.False(t, rt.turnBusy.Load(), "panic 后 busy 标志必须释放")

	// agentState 必须回到 Stop（可以接下一轮）。
	rt.mu.RLock()
	state := rt.agentState
	rt.mu.RUnlock()
	assert.Equal(t, StateStop, state, "panic 后会话状态应复位为 Stop")
}

// TestEnqueueMessageNeverBlocks 验证 EnqueueMessage 真的非阻塞。
//
// 场景：运行时**没有启动**（没人消费 msgQueue）。
// 队列满时旧实现会做一次阻塞发送 `rt.msgQueue <- msg`——
// 队列满 + 无消费者 = 调用方永久卡死。
//
// 断言：塞满队列后再塞一条，必须在有界时间内返回。
func TestEnqueueMessageNeverBlocks(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "nb-s1", Platform: "test"})
	// 注意：**不**启动 Start()——没有消费者。

	// 先把队列塞满。
	for i := 0; i < MaxRetainedMessageCacheSize; i++ {
		rt.msgQueue <- &message.SessionMessage{
			MessageID: fmt.Sprintf("m%d", i),
			SessionID: "nb-s1",
			Platform:  "test",
			Timestamp: time.Now(),
		}
	}
	require.Equal(t, MaxRetainedMessageCacheSize, len(rt.msgQueue), "队列应已被填满")

	// 关键：队列已满，再投一条必须立即返回。
	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.EnqueueMessage(&message.SessionMessage{
			MessageID: "overflow",
			SessionID: "nb-s1",
			Platform:  "test",
			Timestamp: time.Now(),
		})
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("EnqueueMessage 在队列满且无消费者时阻塞了（调用方会被永久卡死）")
	}
}
