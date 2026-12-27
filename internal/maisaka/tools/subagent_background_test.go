package tools_test

// 后台委派接线的行为测试。
//
// 这组测试钉住三件事：
//   - **后台形态真的不阻塞**：调 subagent 工具立即拿到任务 id，
//     而不是等子代理跑完；
//   - **结论在下一轮出现**：任务完成后结论以 "[子代理完成]" 进入
//     延迟队列，在下一轮被合并成一条系统消息（绝不当轮中途注入）；
//   - **status / stop 真的查任务表**：不存在的 id 明确失败，
//     终止运行中的任务后状态变 stopped 且**不再回灌**结论。
//
// ⚠️ 这里用 `package tools_test`（外部测试包）而不是 `package tools`：
// 测试需要用到父包 maisaka 的 Runtime（真正持有 SubAgentTaskManager），
// 而 tools 包**不能** import 父包（maisaka → tools → maisaka 会成环）。
// 外部测试包是 Go 里打破这种测试环的标准做法 ✓。

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/maisaka"
	"github.com/maibot/maibot/internal/maisaka/tools"
)

// backgroundRunner 是一个可控的子代理执行器。
//
// release 未关闭前一直阻塞（模拟真的在跑）；
// close(release) 后返回固定结论。
type backgroundRunner struct {
	release    chan struct{}
	conclusion string
	calls      atomic.Int64
	// sawBackground 记录执行器拿到的 ctx 是否带后台标记。
	sawBackground atomic.Bool
	// ignoreCancel 让执行器**无视取消**：即使 ctx 已被取消也照常返回结论。
	//
	// 这是模拟「取消生效前子代理已经算出了结论」的竞态 ——
	// 没有它就测不出"终态被后来的结果翻转"这个 bug。
	ignoreCancel bool
}

func newBackgroundRunner(conclusion string) *backgroundRunner {
	return &backgroundRunner{release: make(chan struct{}), conclusion: conclusion}
}

// Run 实现 tools.SubAgentRunner。
//
// release 未关闭前一直阻塞（模拟真的在跑）；
// close(release) 后返回固定结论。
//
// ⚠️ 有个**兜底超时**：如果实现退化成同步形态（后台分支没走到），
// 调用方会在这里被阻塞 —— 兜底超时让测试**干净地失败**，
// 而不是整个测试进程挂到 go test 的全局超时（挂住会拖慢整轮验证）。
func (r *backgroundRunner) Run(ctx context.Context, task string, granted []string) (tools.SubAgentOutcome, error) {
	r.calls.Add(1)
	r.sawBackground.Store(tools.IsBackgroundSubagent(ctx))
	if r.ignoreCancel {
		// 无视取消：等放行就返回结论（模拟"取消到达前结论已算好"）。
		select {
		case <-r.release:
			return tools.SubAgentOutcome{Conclusion: r.conclusion}, nil
		case <-time.After(10 * time.Second):
			return tools.SubAgentOutcome{Conclusion: r.conclusion}, nil
		}
	}
	select {
	case <-r.release:
		return tools.SubAgentOutcome{Conclusion: r.conclusion}, nil
	case <-ctx.Done():
		return tools.SubAgentOutcome{}, ctx.Err()
	case <-time.After(10 * time.Second):
		return tools.SubAgentOutcome{Conclusion: r.conclusion}, nil
	}
}

// releaseRunner 放行执行器。
func (r *backgroundRunner) releaseRunner() { close(r.release) }

// newBackgroundRuntime 造一个打开了后台委派开关的运行时。
func newBackgroundRuntime(t *testing.T, runner tools.SubAgentRunner) *maisaka.Runtime {
	t.Helper()
	rt := maisaka.NewRuntime(maisaka.RuntimeOptions{SessionID: "bg-s1", Platform: "test"})
	rt.SetSubAgentRunner(runner)
	// feature flag：打开后台委派。
	rt.SetBackgroundSubagent(true)
	return rt
}

// subagentArgs 构造一次 subagent 工具调用的参数。
func subagentArgs(task string) map[string]any {
	return map[string]any{
		"task":  task,
		"tools": []any{"query_memory"},
	}
}

// waitForTaskStatus 轮询任务状态直到到达期望状态或超时。
func waitForTaskStatus(t *testing.T, ctx *tools.RuntimeContext, taskID string, want tools.SubAgentTaskStatus) tools.SubAgentTaskInfo {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last tools.SubAgentTaskInfo
	for time.Now().Before(deadline) {
		res := tools.HandleSubagentStatus(ctx, tools.Invocation{Arguments: map[string]any{"task_id": taskID}})
		require.True(t, res.Success, "status 查询不应失败: %s", res.ErrorMessage)
		info, ok := ctx.SubAgentTasks.Get(taskID)
		require.True(t, ok, "任务 %s 应存在", taskID)
		last = info
		if info.Status == want {
			return info
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("任务 %s 未在超时前到达状态 %q，最后状态 %q", taskID, want, last.Status)
	return last
}

// TestBackgroundSubagentReturnsHandleAndReportsNextTurn 验证后台委派的三条语义。
//
// 场景：打开后台委派开关后调 subagent 工具。
// 断言：
//   - 工具**立即**返回任务 id（不阻塞在子代理上）；
//   - status 能看到任务从 running 变成 completed；
//   - 结论在**下一轮**以 "[子代理完成]" 出现（延迟队列里），
//     而不是当轮就塞进工具结果。
func TestBackgroundSubagentReturnsHandleAndReportsNextTurn(t *testing.T) {
	runner := newBackgroundRunner("子代理查到了三份资料")
	rt := newBackgroundRuntime(t, runner)
	ctx := rt.BuildToolRuntimeContext()

	// 1. 立即返回任务 id（子代理还在跑，绝不能阻塞）。
	start := time.Now()
	res := tools.HandleSubagent(ctx, tools.Invocation{Arguments: subagentArgs("查三份资料")})
	elapsed := time.Since(start)

	require.True(t, res.Success, "后台委派应成功: %s", res.ErrorMessage)
	assert.Less(t, elapsed, 2*time.Second, "后台形态不应阻塞等待子代理跑完，实际耗时 %s", elapsed)

	taskID, _ := res.StructuredContent["task_id"].(string)
	require.NotEmpty(t, taskID, "应返回任务 id，实际结果 %+v", res.StructuredContent)
	assert.Contains(t, res.Content, taskID, "返回内容应含任务 id")
	assert.NotContains(t, res.Content, "子代理查到了三份资料", "后台形态不应在当轮回灌结论")

	// 子代理是在**独立 goroutine** 里跑的，登记返回时它可能还没真正进入
	// Run —— 所以这里等它真的被启动，而不是断言瞬时值。
	require.Eventually(t, func() bool {
		return runner.calls.Load() >= 1
	}, 5*time.Second, 10*time.Millisecond, "子代理应被启动")

	// 2. status 能看到 running。
	info, ok := ctx.SubAgentTasks.Get(taskID)
	require.True(t, ok, "任务应已登记")
	assert.Equal(t, tools.SubAgentTaskRunning, info.Status, "子代理未放行时应为 running")

	// 3. 放行子代理 → 任务变 completed。
	runner.releaseRunner()
	final := waitForTaskStatus(t, ctx, taskID, tools.SubAgentTaskCompleted)
	assert.Equal(t, "子代理查到了三份资料", final.Conclusion, "完成的任务应带结论")
	assert.True(t, runner.sawBackground.Load(), "后台运行的 ctx 应带后台标记")

	// 4. 结论在**下一轮**以 "[子代理完成]" 出现。
	// 状态变为 completed 与完成回调入队之间有一个很短的窗口（run 解锁后才调用
	// onFinished）；先等入队完成，避免负载高时在回调前把空队列取走。
	require.Eventually(t, func() bool {
		return rt.PendingToolResultCount() >= 1
	}, 5*time.Second, 10*time.Millisecond, "完成回调应把子代理结论放入延迟队列")
	deferred := rt.DrainPendingToolResults()
	assert.Contains(t, deferred, "[子代理完成]", "延迟结果应带子代理完成标记，实际 %q", deferred)
	assert.Contains(t, deferred, "子代理查到了三份资料", "延迟结果应含结论正文，实际 %q", deferred)
	assert.Contains(t, deferred, taskID, "延迟结果应含任务 id，实际 %q", deferred)

	// ⚠️ 结论只能**回灌一次**：如果回灌路径有两条（app hook + runtime sink），
	// 同一条结论会在下一轮出现两次 —— 用户看到的就是"同一段结论重复"。
	assert.Equal(t, 1, strings.Count(deferred, "[子代理完成]"),
		"结论应只回灌一次，实际延迟块 %q", deferred)
	assert.Equal(t, 1, strings.Count(deferred, "子代理查到了三份资料"),
		"结论正文应只出现一次，实际延迟块 %q", deferred)
}

// TestSubagentStatusAndStopReflectTaskState 验证 status/stop 真的查任务表。
//
// 场景：
//   - status 查一个不存在的任务 id ⇒ 明确失败（不是"当前没有任务"这种含糊话）；
//   - stop 一个运行中的任务 ⇒ 成功，状态变 stopped；
//   - 被终止的任务**不再回灌**结论（用户明确不要了就不该再冒出来）。
func TestSubagentStatusAndStopReflectTaskState(t *testing.T) {
	t.Run("开关关闭时保持同步行为", func(t *testing.T) {
		// ⚠️ 默认（开关关闭）必须**保持同步**：subagent 跑完才回结论。
		// 这条断言钉住"默认不改变既有语义"这个硬要求。
		runner := newBackgroundRunner("同步形态的结论")
		rt := maisaka.NewRuntime(maisaka.RuntimeOptions{SessionID: "sync-s1", Platform: "test"})
		rt.SetSubAgentRunner(runner)
		// 不调用 SetBackgroundSubagent ⇒ 默认关闭。
		require.False(t, rt.BackgroundSubagentEnabled(), "后台委派默认应关闭")
		ctx := rt.BuildToolRuntimeContext()

		// 子代理立刻返回结论（同步形态会直接拿到它）。
		runner.releaseRunner()
		res := tools.HandleSubagent(ctx, tools.Invocation{Arguments: subagentArgs("一个简单任务")})
		require.True(t, res.Success, "同步形态应成功: %s", res.ErrorMessage)
		assert.Contains(t, res.Content, "同步形态的结论", "同步形态应直接回灌结论")
		assert.NotContains(t, res.Content, "任务 id", "同步形态不应返回任务 id")

		// 同步形态**不进** [子代理完成] 延迟队列（结论已作为工具结果回了）。
		deferred := rt.DrainPendingToolResults()
		assert.NotContains(t, deferred, "同步形态的结论", "同步形态不应额外回灌结论，实际 %q", deferred)
	})

	t.Run("status 查不存在的任务 id 明确失败", func(t *testing.T) {
		runner := newBackgroundRunner("不该出现的结论")
		rt := newBackgroundRuntime(t, runner)
		ctx := rt.BuildToolRuntimeContext()

		res := tools.HandleSubagentStatus(ctx, tools.Invocation{
			Arguments: map[string]any{"task_id": "subagent-999"},
		})
		assert.False(t, res.Success, "查不存在的任务应失败")
		assert.Contains(t, res.ErrorMessage, "subagent-999", "失败原因应点名任务 id，实际 %q", res.ErrorMessage)
	})

	t.Run("stop 运行中的任务后状态变 stopped 且不回灌结论", func(t *testing.T) {
		runner := newBackgroundRunner("不该出现的结论")
		rt := newBackgroundRuntime(t, runner)
		ctx := rt.BuildToolRuntimeContext()

		res := tools.HandleSubagent(ctx, tools.Invocation{Arguments: subagentArgs("一个长任务")})
		require.True(t, res.Success, "后台委派应成功: %s", res.ErrorMessage)
		taskID, _ := res.StructuredContent["task_id"].(string)
		require.NotEmpty(t, taskID)

		// 终止运行中的任务。
		stopRes := tools.HandleSubagentStop(ctx, tools.Invocation{
			Arguments: map[string]any{"task_id": taskID},
		})
		assert.True(t, stopRes.Success, "终止运行中的任务应成功: %s", stopRes.ErrorMessage)

		// 状态应变 stopped。
		deadline := time.Now().Add(5 * time.Second)
		var status tools.SubAgentTaskStatus
		for time.Now().Before(deadline) {
			info, ok := ctx.SubAgentTasks.Get(taskID)
			require.True(t, ok)
			status = info.Status
			if status == tools.SubAgentTaskStopped {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		assert.Equal(t, tools.SubAgentTaskStopped, status, "被终止的任务状态应为 stopped，实际 %q", status)

		// 再 stop 一次应失败（已经结束了）。
		again := tools.HandleSubagentStop(ctx, tools.Invocation{
			Arguments: map[string]any{"task_id": taskID},
		})
		assert.False(t, again.Success, "已结束的任务不应能再次终止")

		// 被终止的任务**不再回灌**结论。
		time.Sleep(200 * time.Millisecond)
		deferred := rt.DrainPendingToolResults()
		assert.NotContains(t, deferred, "不该出现的结论", "被终止的任务不应回灌结论，实际 %q", deferred)
		assert.False(t, strings.Contains(deferred, "[子代理完成]"), "被终止的任务不应产生子代理完成标记，实际 %q", deferred)
	})

	t.Run("stop 后子代理才返回结论也不得翻转终态", func(t *testing.T) {
		// 竞态场景：用户终止任务时，子代理**恰好**在取消生效前算出了结论。
		//
		// 如果 run() 不用"已被 stopped"短路，这个迟到的结论会：
		//   - 把任务状态从 stopped 改回 completed（与"已终止"的事实矛盾）；
		//   - 触发完成回调 ⇒ 结论被回灌（用户明明不要了却又冒出来）。
		runner := newBackgroundRunner("迟到的结论")
		runner.ignoreCancel = true
		rt := newBackgroundRuntime(t, runner)
		ctx := rt.BuildToolRuntimeContext()

		res := tools.HandleSubagent(ctx, tools.Invocation{Arguments: subagentArgs("一个长任务")})
		require.True(t, res.Success, "后台委派应成功: %s", res.ErrorMessage)
		taskID, _ := res.StructuredContent["task_id"].(string)
		require.NotEmpty(t, taskID)
		require.Eventually(t, func() bool {
			return runner.calls.Load() >= 1
		}, 5*time.Second, 10*time.Millisecond, "子代理应被启动")

		// 先终止，再让子代理返回结论（模拟"取消到达前结论已算好"）。
		stopRes := tools.HandleSubagentStop(ctx, tools.Invocation{
			Arguments: map[string]any{"task_id": taskID},
		})
		require.True(t, stopRes.Success, "终止运行中的任务应成功: %s", stopRes.ErrorMessage)
		runner.releaseRunner()

		// 等子代理真的跑完（它会返回结论）。
		require.Eventually(t, func() bool {
			info, ok := ctx.SubAgentTasks.Get(taskID)
			return ok && info.Status == tools.SubAgentTaskStopped
		}, 5*time.Second, 10*time.Millisecond, "任务应保持 stopped 终态")

		// 再等一会儿，确认迟到的结论没有把它翻回 completed。
		time.Sleep(300 * time.Millisecond)
		info, ok := ctx.SubAgentTasks.Get(taskID)
		require.True(t, ok)
		assert.Equal(t, tools.SubAgentTaskStopped, info.Status,
			"被终止的任务不应被迟到的结论翻回 completed，实际 %q", info.Status)

		deferred := rt.DrainPendingToolResults()
		assert.NotContains(t, deferred, "迟到的结论", "被终止的任务不应回灌迟到的结论，实际 %q", deferred)
	})
}
