package subagent_test

// 本文件是子代理「心跳 / 停滞检测」的行为测试（**唯一一个新测试文件** ✓）。
//
// 它钉住两件事：
//   - **停滞 ⇒ 中止 ⇒ 槽位归零 ⇒ 还能再派活** ✓（TestStalledSubagentIsAbortedAndSlotReleased ✓）
//   - **健康 ⇒ 绝不误杀** ✓（TestHealthySubagentIsNotAborted ✓）
//
// ⚠️ **阈值与时钟都是注入的** ✓ ⇒ 测试**不真的等 450 秒** ✓，
// 而且**不用固定 sleep** ✓：停滞用假时钟精确推进 ✓，健康用「推进 + 握手」
// 的确定性节奏 ✓（每个等待都有界 ✓，超时即 t.Fatal ✓）。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/maisaka"
	"github.com/maibot/maibot/internal/maisaka/subagent"
	"github.com/maibot/maibot/internal/maisaka/tools"
)

// ---- 假时钟（可注入 ⇒ 不真的等 450 秒 ✓）----

// fakeClock 是可控的假时钟：推进时间 ⇒ 到点的定时器立刻触发 ✓。
//
// ⚠️ 定时器回调**不在锁内**执行 ✓（回调里会再次用到时钟 ⇒ 不可重入锁 ✓）。
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

// fakeTimer 是一次性定时器（对应 subagent.Timer ✓）。
type fakeTimer struct {
	clock   *fakeClock
	at      time.Time
	fn      func()
	stopped bool
}

// newFakeClock 造一个从固定时刻起点的假时钟。
func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// Now 返回假时钟的当前时间。
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// AfterFunc 登记一个到点回调。
func (c *fakeClock) AfterFunc(d time.Duration, f func()) subagent.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, at: c.now.Add(d), fn: f}
	c.timers = append(c.timers, t)
	return t
}

// Stop 取消定时器（已触发过则返回 false ✓）。
func (t *fakeTimer) Stop() bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.stopped {
		return false
	}
	t.stopped = true
	return true
}

// Advance 推进假时钟并触发所有到点的定时器（**不 sleep** ✓）。
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var due *fakeTimer
		for _, t := range c.timers {
			if t.stopped || t.at.After(c.now) {
				continue
			}
			if due == nil || t.at.Before(due.at) {
				due = t
			}
		}
		if due == nil {
			c.mu.Unlock()
			return
		}
		due.stopped = true
		c.mu.Unlock()
		// 回调在锁外跑 ✓：回调可能再次登记定时器（看门狗重新挂表 ✓）。
		due.fn()
	}
}

// ---- 公共夹具 ----

// stallFixture 是一条停滞检测的测试夹具。
type stallFixture struct {
	rt      *maisaka.Runtime
	ctx     *tools.RuntimeContext
	clock   *fakeClock
	taskIDs []string
}

// newStallFixture 造一个「后台委派已打开」的运行时，并注入短阈值 + 假时钟 ✓。
//
// idleTimeout / toolTimeout 是**注入的短阈值** ✓（不真的等 450 秒 ✓）。
func newStallFixture(t *testing.T, idleTimeout, toolTimeout time.Duration, runner tools.SubAgentRunner) *stallFixture {
	t.Helper()
	clock := newFakeClock()
	rt := maisaka.NewRuntime(maisaka.RuntimeOptions{SessionID: "stall-fixture", Platform: "test"})
	rt.SetSubAgentRunner(runner)
	rt.SetBackgroundSubagent(true)
	rt.SetSubAgentStallConfig(subagent.StallConfig{
		IdleTimeout: idleTimeout,
		ToolTimeout: toolTimeout,
		Clock:       clock,
	})
	ctx := rt.BuildToolRuntimeContext()
	return &stallFixture{rt: rt, ctx: ctx, clock: clock}
}

// dispatch 派一个后台子代理任务，返回任务 id。
func (f *stallFixture) dispatch(t *testing.T, description string) string {
	t.Helper()
	res := tools.HandleSubagent(f.ctx, tools.Invocation{Arguments: map[string]any{
		"task":  description,
		"tools": []any{"query_memory"},
	}})
	require.True(t, res.Success, "派发子代理应成功：%s", res.ErrorMessage)
	background, _ := res.StructuredContent["background"].(bool)
	require.True(t, background, "应当走后台形态")
	id, _ := res.StructuredContent["task_id"].(string)
	require.NotEmpty(t, id, "应拿到任务 id")
	f.taskIDs = append(f.taskIDs, id)
	return id
}

// waitFor 轮询直到条件成立或超时（**有界** ✓，超时就 t.Fatal ✓）。
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待「%s」超时（%s）", what, timeout)
}

// ---- 测试 1：停滞 ⇒ 中止 ⇒ 槽位归零 ⇒ 还能再派活 ----

// TestStalledSubagentIsAbortedAndSlotReleased 验证停滞子代理会被中止，且**槽位归零** ✓。
//
// 场景：把后台子代理槽位**占满**（3 个，见 tools.SubagentMaxRunningTasks ✓），
// 每个都「卡住不动」⇒ 再派活必须被拒（证明槽位确实被占住 ✓）。
// 然后推进假时钟越过阈值 ⇒ 看门狗判定停滞 ⇒ 中止 ⇒
//   - 任务状态离开 running（不再占槽位 ✓）；
//   - 并发计数归零 ✓；
//   - **又能再派出新任务** ✓（否则就是「一次卡死 ⇒ 永久瘫痪」✗）。
func TestStalledSubagentIsAbortedAndSlotReleased(t *testing.T) {
	const (
		idleTimeout = 100 * time.Second
		toolTimeout = 200 * time.Second
	)
	cases := []struct {
		name string
		// report 是子代理在「卡住」之前发出的最后一条进展汇报（nil = 一条都不发 ✓）。
		report func(reporter subagent.ProgressReporter)
		// advance 是推进假时钟的时长（必须越过对应档位的阈值 ✓）。
		advance time.Duration
	}{
		{
			name:    "闲置停滞（450s 档位）",
			report:  nil,
			advance: idleTimeout + time.Second,
		},
		{
			name: "工具内停滞（1200s 档位）",
			report: func(reporter subagent.ProgressReporter) {
				reporter.ToolStart("run_command")
			},
			advance: toolTimeout + time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// ready 通道：子代理跑起来（并汇报完最后一条进展）后才推进时钟 ✓
			// ⇒ 不依赖 goroutine 调度顺序 ⇒ 不 flaky ✓。
			ready := make(chan struct{}, tools.SubagentMaxRunningTasks+1)
			runner := tools.SubAgentRunnerFunc(func(ctx context.Context, task string, granted []string) (tools.SubAgentOutcome, error) {
				reporter := subagent.ProgressReporterFrom(ctx)
				if reporter == nil {
					// ⚠️ 不能在子 goroutine 里调 require（FailNow 只能从测试 goroutine 调 ✓）。
					return tools.SubAgentOutcome{}, errors.New("后台子代理的 ctx 里缺少进展汇报器")
				}
				if tc.report != nil {
					tc.report(reporter)
				}
				ready <- struct{}{}
				// 卡住不动：一直等到被中止（ctx 取消）✓。
				<-ctx.Done()
				return tools.SubAgentOutcome{}, ctx.Err()
			})

			f := newStallFixture(t, idleTimeout, toolTimeout, runner)
			defer func() {
				for _, id := range f.taskIDs {
					f.ctx.SubAgentTasks.Stop(id)
				}
			}()

			// 占满全部后台槽位 ✓。
			for i := 0; i < tools.SubagentMaxRunningTasks; i++ {
				f.dispatch(t, "卡住的任务")
			}
			for i := 0; i < tools.SubagentMaxRunningTasks; i++ {
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Fatal("子代理未在超时前开始运行")
				}
			}
			require.Equal(t, tools.SubagentMaxRunningTasks, f.rt.SubAgentTasks().RunningCount(),
				"槽位应已被占满")

			// 槽位占满 ⇒ 再派活必须被拒（证明「卡死 ⇒ 派不出活」的真实症状 ✓）。
			res := tools.HandleSubagent(f.ctx, tools.Invocation{Arguments: map[string]any{
				"task":  "再多派一个",
				"tools": []any{"query_memory"},
			}})
			require.False(t, res.Success, "槽位占满时不应再派出新任务")
			assert.Contains(t, res.ErrorMessage, "上限", "应说明是并发上限挡住了新任务")

			// 推进假时钟 ⇒ 越过阈值 ⇒ 判定停滞 ✓。
			f.clock.Advance(tc.advance)

			// 停滞 ⇒ 中止 ⇒ 槽位归零 ✓。
			waitFor(t, 5*time.Second, "停滞子代理被中止", func() bool {
				return f.rt.SubAgentTasks().RunningCount() == 0
			})
			for _, id := range f.taskIDs {
				info, ok := f.rt.SubAgentTasks().Get(id)
				require.True(t, ok, "任务 %s 应仍可查", id)
				assert.NotEqual(t, maisaka.SubAgentRunning, info.Status,
					"停滞的任务不该还停在 running（否则槽位不会释放）")
				assert.Contains(t, info.ErrorMessage, "停滞",
					"任务 %s 应说明是被停滞检测中止的", id)
			}

			// 又能再派出新任务 ✓（槽位真的还回来了 ✓）。
			newID := f.dispatch(t, "停滞之后的新任务")
			assert.NotEmpty(t, newID)
			assert.Equal(t, 1, f.rt.SubAgentTasks().RunningCount(),
				"新任务应占住一个刚释放出来的槽位")
		})
	}
}

// ---- 测试 2：健康 ⇒ 绝不误杀 ----

// TestHealthySubagentIsNotAborted 验证正常在跑的任务**不会被**停滞检测误杀 ✓。
//
// ⚠️ 这条比「停滞被中止」更难 ✓ —— 误杀 ⇒ 用户觉得「代理随机停」✗。
// 场景：子代理持续汇报进展，**虚拟时间累计远超阈值** ✓
// （不汇报的话早就该被判停滞了 ✓）⇒ 任务必须正常跑完 ✓。
func TestHealthySubagentIsNotAborted(t *testing.T) {
	const (
		idleTimeout = 100 * time.Second
		toolTimeout = 200 * time.Second
	)
	cases := []struct {
		name string
		// report 是一轮进展汇报的内容（两种健康形态 ✓）。
		report func(reporter subagent.ProgressReporter, round int)
	}{
		{
			name: "每轮模型请求都汇报",
			report: func(reporter subagent.ProgressReporter, round int) {
				reporter.RoundStart(round)
				reporter.RoundEnd(round)
			},
		},
		{
			name: "每轮工具调用都汇报",
			report: func(reporter subagent.ProgressReporter, round int) {
				reporter.ToolStart("query_memory")
				reporter.ToolEnd("query_memory")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const rounds = 5
			tick := make(chan struct{})
			ack := make(chan struct{})
			// finish 让子代理在跑完全部轮次后**继续等** ✓ ⇒ 测试断言期间它一定还在跑 ✓
			// （否则子代理可能提前跑完 ⇒ 断言与时序赛跑 ⇒ flaky ✗）。
			finish := make(chan struct{})
			runner := tools.SubAgentRunnerFunc(func(ctx context.Context, task string, granted []string) (tools.SubAgentOutcome, error) {
				reporter := subagent.ProgressReporterFrom(ctx)
				if reporter == nil {
					// ⚠️ 不能在子 goroutine 里调 require（FailNow 只能从测试 goroutine 调 ✓）。
					return tools.SubAgentOutcome{}, errors.New("后台子代理的 ctx 里缺少进展汇报器")
				}
				for round := 0; round < rounds; round++ {
					select {
					case <-tick:
					case <-ctx.Done():
						return tools.SubAgentOutcome{}, ctx.Err()
					}
					tc.report(reporter, round)
					ack <- struct{}{}
				}
				select {
				case <-finish:
				case <-ctx.Done():
					return tools.SubAgentOutcome{}, ctx.Err()
				}
				return tools.SubAgentOutcome{Conclusion: "健康完成"}, nil
			})

			f := newStallFixture(t, idleTimeout, toolTimeout, runner)
			defer func() {
				for _, id := range f.taskIDs {
					f.ctx.SubAgentTasks.Stop(id)
				}
			}()

			id := f.dispatch(t, "健康的长任务")

			// 每一轮：推进虚拟时间（累计远超阈值 ✓）→ 让子代理汇报进展 ✓。
			// ⚠️ 顺序很重要：先推进、后汇报 ⇒ 任何时刻「距上次进展」都 < 阈值 ✓
			// ⇒ 若看门狗误判，断言立刻变红 ✓。
			for round := 0; round < rounds; round++ {
				f.clock.Advance(idleTimeout / 2)
				select {
				case tick <- struct{}{}:
				case <-time.After(5 * time.Second):
					t.Fatal("子代理未在超时前接受进展指令")
				}
				select {
				case <-ack:
				case <-time.After(5 * time.Second):
					t.Fatal("子代理未在超时前汇报进展")
				}
				info, ok := f.rt.SubAgentTasks().Get(id)
				require.True(t, ok, "任务应仍可查")
				assert.Equal(t, maisaka.SubAgentRunning, info.Status,
					"健康任务在跑的过程中绝不能被误杀")
			}

			// 跑完 ⇒ 正常完成（没有被中止 ✓），槽位自然归还 ✓。
			close(finish)
			waitFor(t, 5*time.Second, "健康任务正常完成", func() bool {
				info, ok := f.rt.SubAgentTasks().Get(id)
				return ok && info.Status == maisaka.SubAgentCompleted
			})
			info, ok := f.rt.SubAgentTasks().Get(id)
			require.True(t, ok)
			assert.Equal(t, "健康完成", info.Conclusion, "结论应原样保留")
			assert.NotContains(t, info.ErrorMessage, "停滞", "健康任务不该有停滞错误")
			assert.Equal(t, 0, f.rt.SubAgentTasks().RunningCount(), "完成后槽位应归零")
		})
	}
}
