package subagent

// 子代理运行的生命周期测试：上下文取消与 panic 隔离。
//
// 两条关键保证（对应 RunRounds 的调用场景——子代理跑在主会话的关键路径上）：
//   - **上下文取消**：ctx 被取消后必须**有界返回**，不能挂住、
//     不能泄漏 goroutine，也不能继续发起新的模型请求；
//   - **panic 隔离**：模型调用或工具执行里的 panic 不得打穿调用方
//     （一个子代理的 panic 不该拖垮整个 bot 进程）。

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSubagentRunStopsOnContextCancel 验证上下文取消后子代理有界结束。
//
// 场景：模型调用阻塞在 ctx.Done() 上（模拟真实 LLM 请求等待取消），
// 另一侧取消 ctx。断言：
//   - RunRounds 在有界时间内返回（不挂住）；
//   - 结论里明确说明"已取消"（调用方能区分被中止与真出错）；
//   - 取消后不再发起新的模型请求（调用次数有界）。
func TestSubagentRunStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls int64
	caller := func(ctx context.Context, _ []string, _ bool) (RoundResult, error) {
		atomic.AddInt64(&calls, 1)
		// 模拟真实模型请求：一直等到上下文被取消。
		<-ctx.Done()
		return RoundResult{}, ctx.Err()
	}
	executor := func(context.Context, ToolCall) (string, bool, error) {
		return "", true, nil
	}

	// 在独立 goroutine 里跑，主测试负责计时与取消。
	type outcome struct {
		conclusion string
		usage      map[string]int
	}
	done := make(chan outcome, 1)
	go func() {
		c, u := RunRounds(ctx, "长任务", 5, caller, executor)
		done <- outcome{conclusion: c, usage: u}
	}()

	// 给它一点时间进入模型调用，然后取消。
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case got := <-done:
		assert.Contains(t, got.conclusion, "已取消",
			"结论应说明运行被取消，实际: %q", got.conclusion)
		assert.Contains(t, got.conclusion, context.Canceled.Error(),
			"结论应包含取消原因，实际: %q", got.conclusion)
		assert.NotEmpty(t, got.conclusion, "取消时也应有结论（供调用方判断发生了什么）")
	case <-time.After(5 * time.Second):
		t.Fatal("上下文取消后 RunRounds 未在有界时间内返回（可能挂住或泄漏 goroutine）")
	}

	// 取消后不应再有新的模型请求（调用次数必须是有界的）。
	assert.LessOrEqual(t, atomic.LoadInt64(&calls), int64(2),
		"取消后不应继续发起模型请求，实际调用 %d 次", atomic.LoadInt64(&calls))
}

// TestSubagentRunIsolatesPanic 验证 panic 不会打穿调用方。
//
// 两种 panic 形态都要覆盖：
//   - 模型调用里 panic；
//   - 工具执行里 panic。
//
// 断言：调用方拿到的是**结论字符串**（不是 panic），
// 且结论里说明是 panic 导致，不会静默变成空结论。
func TestSubagentRunIsolatesPanic(t *testing.T) {
	t.Run("模型调用 panic", func(t *testing.T) {
		caller := func(context.Context, []string, bool) (RoundResult, error) {
			panic("模型客户端内部崩溃")
		}
		executor := func(context.Context, ToolCall) (string, bool, error) {
			return "", true, nil
		}

		var (
			conclusion string
			usage      map[string]int
		)
		require.NotPanics(t, func() {
			conclusion, usage = RunRounds(context.Background(), "任务", 3, caller, executor)
		}, "模型调用的 panic 不得打穿调用方")

		assert.NotEmpty(t, conclusion, "panic 后也应有结论（说明发生了什么），不能是空串")
		assert.Contains(t, conclusion, "panic", "结论应说明是 panic 导致，实际: %q", conclusion)
		assert.Contains(t, conclusion, "模型客户端内部崩溃", "结论应带上 panic 内容，实际: %q", conclusion)
		assert.Empty(t, usage, "panic 时不应有工具调用统计")
	})

	t.Run("工具执行 panic", func(t *testing.T) {
		caller := func(context.Context, []string, bool) (RoundResult, error) {
			return RoundResult{
				Content:   "先查一下",
				ToolCalls: []ToolCall{{CallID: "c1", FuncName: "query_memory", Args: map[string]any{"query": "x"}}},
			}, nil
		}
		executor := func(context.Context, ToolCall) (string, bool, error) {
			panic("工具实现内部崩溃")
		}

		var (
			conclusion string
			usage      map[string]int
		)
		require.NotPanics(t, func() {
			conclusion, usage = RunRounds(context.Background(), "任务", 3, caller, executor)
		}, "工具执行的 panic 不得打穿调用方")

		assert.NotEmpty(t, conclusion, "工具 panic 后也应有结论，不能是空串")
		// 调用次数仍要被记录：这个 caller 每轮都要求调工具，
		// maxRounds=3 → 第 0/1/2 轮各调一次（第 3 轮是最后一轮，不再调工具），
		// 所以恰好 3 次。panic 不该让计数丢失。
		assert.Equal(t, 3, usage["query_memory"], "工具调用次数仍应被记录")
	})

	t.Run("工具 panic 不应中断后续轮次", func(t *testing.T) {
		round := int64(0)
		caller := func(context.Context, []string, bool) (RoundResult, error) {
			n := atomic.AddInt64(&round, 1)
			if n == 1 {
				return RoundResult{
					Content:   "先查一下",
					ToolCalls: []ToolCall{{CallID: "c1", FuncName: "query_memory"}},
				}, nil
			}
			return RoundResult{Content: "结论：查完了"}, nil
		}
		executor := func(context.Context, ToolCall) (string, bool, error) {
			panic("工具实现内部崩溃")
		}

		var conclusion string
		require.NotPanics(t, func() {
			conclusion, _ = RunRounds(context.Background(), "任务", 3, caller, executor)
		}, "工具执行的 panic 不得打穿调用方")

		// 工具 panic 只是这一次工具调用的失败，子代理应继续跑完并给出结论。
		assert.True(t, strings.Contains(conclusion, "查完了"),
			"工具 panic 后子代理应继续并给出最终结论，实际: %q", conclusion)
	})
}
