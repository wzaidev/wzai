package maisaka

// 回合后自我复盘（self_review）的行为测试。
//
// 契约：
//   - **异步**：复盘绝不能阻塞主回复链路（调用方必须立刻返回）；
//   - **容错**：复盘失败（返回 error）或 panic 都不能逃逸，更不能打断对话；
//   - **不破坏状态**：失败的复盘不得损坏会话历史。
//
// 这些是主链路的关键属性：复盘是“增强”，失败只应少一次沉淀，
// 绝不能让用户这一轮的话丢掉或让进程崩掉。

import (
	"context"
	"sync"
	"testing"
	"time"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockingSelfReviewRunner 会一直阻塞到放行，用于验证“异步不阻塞主链路”。
type blockingSelfReviewRunner struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingSelfReviewRunner) RunSelfReview(_ context.Context, _ string) (string, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return "沉淀了阻塞测试", nil
}

// panickingSelfReviewRunner 直接 panic，用于验证 panic 不逃逸。
type panickingSelfReviewRunner struct {
	started chan struct{}
	once    sync.Once
}

func (p *panickingSelfReviewRunner) RunSelfReview(_ context.Context, _ string) (string, error) {
	p.once.Do(func() { close(p.started) })
	panic("复盘执行器内部崩溃")
}

// failingSelfReviewRunner 返回错误，用于验证失败不影响主链路。
type failingSelfReviewRunner struct {
	started chan struct{}
	once    sync.Once
}

func (f *failingSelfReviewRunner) RunSelfReview(_ context.Context, _ string) (string, error) {
	f.once.Do(func() { close(f.started) })
	return "", context.DeadlineExceeded
}

// panickingConsolidator 在整合阶段 panic（自我复盘之后的自动整合）。
type panickingConsolidator struct {
	started chan struct{}
	once    sync.Once
}

func (p *panickingConsolidator) ConsolidateSkills(_ bool, _ int) (string, error) {
	p.once.Do(func() { close(p.started) })
	panic("整合器内部崩溃")
}

// selfReviewTestHistory 构造一条可复盘的用户消息历史。
func selfReviewTestHistory() []maisakaCtx.Message {
	return []maisakaCtx.Message{
		&maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{
				VisibleText: "用户说的话",
				TS:          time.Unix(1, 0),
			},
			Original: &maisakaCtx.SessionMessageRef{MessageID: "m1"},
		},
		&maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{
				VisibleText: "助手的回复",
				TS:          time.Unix(2, 0),
			},
			Original: &maisakaCtx.SessionMessageRef{MessageID: "m2"},
		},
	}
}

// historySnapshot 取会话历史的浅快照，用于比对“状态是否被破坏”。
func historySnapshot(history []maisakaCtx.Message) []string {
	out := make([]string, 0, len(history))
	for _, msg := range history {
		out = append(out, string(msg.Role())+"|"+msg.ProcessedPlainText())
	}
	return out
}

// TestSelfReviewDoesNotBlockMainReplyPath 验证复盘异步执行、绝不阻塞主链路。
//
// 复盘执行器被故意阻塞住；如果 selfReviewAfterTurn 是同步的，
// 调用方会被卡住，测试会超时失败。
func TestSelfReviewDoesNotBlockMainReplyPath(t *testing.T) {
	runner := &blockingSelfReviewRunner{started: make(chan struct{}), release: make(chan struct{})}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.chatHistory = selfReviewTestHistory()
	rt.SetSelfReviewRunner(runner)
	engine := NewReasoningEngine(rt)

	before := historySnapshot(rt.chatHistory)

	done := make(chan struct{})
	go func() {
		defer close(done)
		engine.selfReviewAfterTurn(context.Background())
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("selfReviewAfterTurn 被复盘阻塞了，主回复链路会被卡住")
	}

	// 复盘确实在后台跑起来了（还没结束）。
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("后台复盘没有被触发")
	}

	// 放行后应能正常收尾。
	close(runner.release)

	// 主链路返回期间会话历史不得被改动。
	assert.Equal(t, before, historySnapshot(rt.chatHistory), "异步复盘不应改动会话历史")
}

// TestSelfReviewFailureIsContained 验证复盘失败与 panic 都被隔离。
//
// 两种失败形态都要覆盖：
//   - 返回 error（超时）→ 只记日志；
//   - 直接 panic → 被 goroutine 内的 recover 吞掉，不逃逸、不崩进程。
//
// 两种情况下会话历史都必须保持原样。
func TestSelfReviewFailureIsContained(t *testing.T) {
	t.Run("返回错误", func(t *testing.T) {
		runner := &failingSelfReviewRunner{started: make(chan struct{})}
		rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
		rt.chatHistory = selfReviewTestHistory()
		rt.SetSelfReviewRunner(runner)
		engine := NewReasoningEngine(rt)

		before := historySnapshot(rt.chatHistory)
		engine.selfReviewAfterTurn(context.Background())

		select {
		case <-runner.started:
		case <-time.After(2 * time.Second):
			t.Fatal("复盘没有被触发")
		}

		// 给后台 goroutine 一点时间跑完错误分支。
		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, before, historySnapshot(rt.chatHistory), "失败的复盘不应损坏会话历史")
	})

	t.Run("执行器 panic", func(t *testing.T) {
		runner := &panickingSelfReviewRunner{started: make(chan struct{})}
		rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
		rt.chatHistory = selfReviewTestHistory()
		rt.SetSelfReviewRunner(runner)
		engine := NewReasoningEngine(rt)

		before := historySnapshot(rt.chatHistory)
		engine.selfReviewAfterTurn(context.Background())

		select {
		case <-runner.started:
		case <-time.After(2 * time.Second):
			t.Fatal("复盘没有被触发")
		}

		// panic 若未被 recover，会直接让整个测试进程崩溃——
		// 这里能跑到下一行就说明 panic 被隔离了。
		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, before, historySnapshot(rt.chatHistory), "panic 过的复盘不应损坏会话历史")
	})

	t.Run("整合器 panic", func(t *testing.T) {
		runner := &fakeSelfReviewRunner{summary: "沉淀了一本技能"}
		consolidator := &panickingConsolidator{started: make(chan struct{})}
		rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
		rt.chatHistory = selfReviewTestHistory()
		rt.SetSelfReviewRunner(runner)
		rt.SetSkillConsolidator(consolidator)
		engine := NewReasoningEngine(rt)

		before := historySnapshot(rt.chatHistory)
		engine.selfReviewAfterTurn(context.Background())

		select {
		case <-consolidator.started:
		case <-time.After(2 * time.Second):
			t.Fatal("自动整合没有被触发")
		}

		// 整合阶段 panic 同样必须被隔离。
		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, before, historySnapshot(rt.chatHistory), "整合 panic 不应损坏会话历史")
	})
}

// TestSelfReviewDoesNotMutateConversationState 验证复盘全程只读会话历史。
//
// 复盘材料是历史的一份**副本**（文本），复盘本身不允许回写历史。
func TestSelfReviewDoesNotMutateConversationState(t *testing.T) {
	runner := &fakeSelfReviewRunner{summary: "沉淀了 X"}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.chatHistory = selfReviewTestHistory()
	rt.SetSelfReviewRunner(runner)
	engine := NewReasoningEngine(rt)

	before := historySnapshot(rt.chatHistory)
	engine.selfReviewAfterTurn(context.Background())
	waitFor(t, 2*time.Second, func() bool { return runner.callCount() >= 1 })

	assert.Equal(t, before, historySnapshot(rt.chatHistory), "复盘不得改写会话历史")
	require.NotEmpty(t, runner.transcript, "复盘应拿到对话材料")
	assert.Contains(t, runner.transcript, "用户说的话")
	assert.Contains(t, runner.transcript, "助手的回复")
}
