package wzai

// 本文件移植 src/maisaka/subagent_tasks.py。
//
// 后台子代理任务的登记与生命周期管理。

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/wzai/subagent"
)

// SubAgentTaskStatus 是子代理任务状态。
type SubAgentTaskStatus string

const (
	SubAgentRunning   SubAgentTaskStatus = "running"
	SubAgentCompleted SubAgentTaskStatus = "completed"
	SubAgentFailed    SubAgentTaskStatus = "failed"
	SubAgentStopped   SubAgentTaskStatus = "stopped"
)

// SubAgentOutcome 是子代理一次完整运行的产出。
type SubAgentOutcome struct {
	Conclusion string
	ToolUsage  map[string]int
}

// SubAgentTask 是一个后台子代理任务，对应 Python 的 SubAgentTask。
type SubAgentTask struct {
	TaskID       string
	Description  string
	GrantedTools []string
	StartedAt    float64
	FinishedAt   float64
	Status       SubAgentTaskStatus
	ToolUsage    map[string]int
	Conclusion   string
	ErrorMessage string
	cancel       context.CancelFunc
	// watchdog 是本任务的**停滞看门狗**（心跳 / 停滞检测 ✓）。
	//
	// 到阈值（闲置 450s / 工具内 1200s，照抄 Hermes ✓）⇒ 判定子代理卡住
	// ⇒ 中止它（取消 ctx）⇒ 任务状态离开 running ⇒ **并发槽位立即释放** ✓。
	watchdog *subagent.StallWatchdog
	// stalledAt 只看门狗判停滞时设置；它限定真实结果的回收窗口。
	// CancelAll 会清空它，避免运行时停止后迟到的结果重新回灌。
	stalledAt time.Time
}

// ElapsedSeconds 返回任务已经运行（或总共运行）的秒数。
func (t *SubAgentTask) ElapsedSeconds(now float64) float64 {
	end := t.FinishedAt
	if end == 0 {
		end = now
	}
	return end - t.StartedAt
}

// FormatToolUsage 把工具调用次数整理成一行说明。对应 Python 的 format_tool_usage。
func FormatToolUsage(usage map[string]int) string {
	if len(usage) == 0 {
		return "未调用工具"
	}
	parts := make([]string, 0, len(usage))
	for name, count := range usage {
		parts = append(parts, fmt.Sprintf("%s×%d", name, count))
	}
	return joinStrings(parts, "、")
}

// SubAgentRunnerFunc 是实际运行子代理并返回结论的函数。
type SubAgentRunnerFunc func(ctx context.Context, task *SubAgentTask) (SubAgentOutcome, error)

// SubAgentFinishedCallback 是任务自然结束时的回调。
type SubAgentFinishedCallback func(task *SubAgentTask)

// SubAgentTaskManager 登记并管理一个会话内的后台子代理任务，
// 对应 Python 的 SubAgentTaskManager。
type SubAgentTaskManager struct {
	mu          sync.Mutex
	tasks       map[string]*SubAgentTask
	taskCounter int
	// stall 是**停滞检测**配置（阈值 + 时钟，均可注入 ✓）。
	//
	// 默认值照抄 Hermes：闲置 450s / 工具内 1200s
	// （reference/hermes-agent-main/tools/delegate_tool.py:107-113 ✓）。
	stall subagent.StallConfig
}

// NewSubAgentTaskManager 创建任务管理器。
func NewSubAgentTaskManager() *SubAgentTaskManager {
	return &SubAgentTaskManager{
		tasks: make(map[string]*SubAgentTask),
		stall: subagent.DefaultStallConfig(),
	}
}

// SetStallConfig 注入停滞检测配置（阈值 + 时钟）。
//
// ⚠️ **阈值与时钟必须可注入** ✓：测试用短阈值 ⇒ 不真的等 450 秒 ✓；
// 生产用默认值（Hermes 口径 ✓）。
func (m *SubAgentTaskManager) SetStallConfig(cfg subagent.StallConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stall = cfg
}

// stallConfigLocked 读取当前停滞检测配置。
func (m *SubAgentTaskManager) stallConfigLocked() subagent.StallConfig {
	return m.stall
}

// stallNowLocked 使用与看门狗相同的时钟，测试无需真实等待两秒宽限期。
func (m *SubAgentTaskManager) stallNowLocked() time.Time {
	if m.stall.Clock != nil {
		return m.stall.Clock.Now()
	}
	return time.Now()
}

// RunningCount 返回当前仍在运行的任务数量。
func (m *SubAgentTaskManager) RunningCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, t := range m.tasks {
		if t.Status == SubAgentRunning {
			n++
		}
	}
	return n
}

// Get 按 id 取任务。
func (m *SubAgentTaskManager) Get(taskID string) (*SubAgentTask, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[taskID]
	if !ok {
		return nil, false
	}
	// 返回快照：调用方在锁外读字段不会与 run() 的写入竞争。
	snap := *t
	return &snap, true
}

// ListTasks 按启动顺序返回全部已登记任务。
func (m *SubAgentTaskManager) ListTasks() []*SubAgentTask {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*SubAgentTask, 0, len(m.tasks))
	for _, t := range m.tasks {
		snap := *t
		out = append(out, &snap)
	}
	sortTasksByStartedAt(out)
	return out
}

// AllocateTaskID 分配下一个任务 id。
func (m *SubAgentTaskManager) AllocateTaskID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.taskCounter++
	return fmt.Sprintf("subagent-%d", m.taskCounter)
}

// Start 登记一个任务并在后台开始运行。
//
// 对应 Python 的 SubAgentTaskManager.start。
func (m *SubAgentTaskManager) Start(taskID, description string, grantedTools []string, runner SubAgentRunnerFunc, onFinished SubAgentFinishedCallback) *SubAgentTask {
	return m.StartWithContext(context.Background(), taskID, description, grantedTools, runner, onFinished)
}

// StartWithContext 登记后台任务，并继承 parentCtx 的值（模型覆盖 / 群级沙盒
// 目标）但不继承其取消信号；任务自己持有可取消的 ctx 供 Stop/CancelAll 使用。
func (m *SubAgentTaskManager) StartWithContext(parentCtx context.Context, taskID, description string, grantedTools []string, runner SubAgentRunnerFunc, onFinished SubAgentFinishedCallback) *SubAgentTask {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(parentCtx))

	// 停滞看门狗：到阈值（闲置 450s / 工具内 1200s）⇒ 判定子代理卡住
	// ⇒ 中止它（取消 ctx）⇒ 任务状态离开 running ⇒ **并发槽位立即释放** ✓。
	//
	// ⚠️ 关键：**不能一直等下去** ✗ —— 一直等 ⇒ 槽位被永久占住 ✗ ⇒
	// 代理再也派不出活 ✗ ⇒ 「代理某天就不动了」且极难查 ✗。
	//
	// 看门狗必须在**登记任务之前**建好 ⇒ 它的字段在任务对外可见前就定型 ✓
	// （避免 Get/ListTasks 的快照读到竞争中的字段 ✓）。
	m.mu.Lock()
	stallCfg := m.stallConfigLocked()
	m.mu.Unlock()

	watchdog := subagent.NewStallWatchdog(stallCfg, func(reason string) {
		m.abortStalled(taskID, reason)
	})

	task := &SubAgentTask{
		TaskID:       taskID,
		Description:  description,
		GrantedTools: append([]string(nil), grantedTools...),
		StartedAt:    float64(time.Now().UnixNano()) / 1e9,
		Status:       SubAgentRunning,
		ToolUsage:    map[string]int{},
		cancel:       cancel,
		watchdog:     watchdog,
	}
	m.mu.Lock()
	m.tasks[taskID] = task
	m.dropOldFinishedTasksLocked()
	m.mu.Unlock()

	// 把看门狗（进展汇报器）挂进 ctx ⇒ 子代理循环（subagent.RunRounds ✓）
	// 每轮 / 每个工具都会汇报进展 ⇒ 看门狗据此判断「有没有在动」✓。
	ctx = subagent.WithProgressReporter(ctx, watchdog)
	watchdog.Start()

	go m.run(ctx, task, runner, onFinished)
	return task
}

// abortStalled 中止一个被判定为停滞的任务。
//
// ⇒ 取消 ctx（中止子代理 ✓）⇒ 状态置为 failed（**离开 running** ✓）
// ⇒ RunningCount 立刻少一个 ⇒ **并发槽位释放** ✓ ⇒ 还能再派出新任务 ✓。
func (m *SubAgentTaskManager) abortStalled(taskID, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok || task.Status != SubAgentRunning {
		return
	}
	if task.cancel != nil {
		task.cancel()
	}
	task.Status = SubAgentFailed
	task.ErrorMessage = fmt.Sprintf("子代理停滞超时，已中止：%s", reason)
	task.stalledAt = m.stallNowLocked()
	task.FinishedAt = float64(time.Now().UnixNano()) / 1e9
}

// recoverStalledResultLocked 在 Hermes 的两秒宽限窗口内收回真实结果。
// 手动停止、全局取消、运行器报错或空结论都不能走这条恢复路径。
func (m *SubAgentTaskManager) recoverStalledResultLocked(
	task *SubAgentTask,
	outcome SubAgentOutcome,
	runErr error,
) bool {
	if task.Status != SubAgentFailed || task.stalledAt.IsZero() || runErr != nil || outcome.Conclusion == "" {
		return false
	}
	elapsed := m.stallNowLocked().Sub(task.stalledAt)
	if elapsed < 0 || elapsed > subagent.StaleResultGrace {
		return false
	}
	task.Conclusion = outcome.Conclusion
	task.ToolUsage = outcome.ToolUsage
	task.Status = SubAgentCompleted
	task.ErrorMessage = ""
	task.stalledAt = time.Time{}
	return true
}

// run 运行任务并记录结果。
func (m *SubAgentTaskManager) run(ctx context.Context, task *SubAgentTask, runner SubAgentRunnerFunc, onFinished SubAgentFinishedCallback) {
	// 看门狗必须在任务结束时停掉 ⇒ 不再留定时器（不漏资源 ✓）。
	if task.watchdog != nil {
		defer task.watchdog.Stop()
	}
	defer func() {
		if onFinished != nil {
			onFinished(task)
		}
	}()

	outcome, err := runner(ctx, task)

	// 任务字段的写入必须持锁：Stop/Get/List 等读取方与并发任务
	// 都可能同时访问（-race 实测过无锁写会竞争）。
	m.mu.Lock()
	defer m.mu.Unlock()
	task.FinishedAt = float64(time.Now().UnixNano()) / 1e9

	// ⚠️ 任务已被 Stop() **或停滞看门狗**中止时，**不能**再用运行结果覆盖状态。
	//
	// 否则会出现这个竞态：Stop() 把状态置为 stopped → 运行中的子代理
	// 恰好在取消生效前跑完并返回了结论 → 这里把状态改回 completed
	// ⇒ 用户明明已经终止了任务，结论却仍然被回灌（且状态显示 completed，
	// 与"已终止"的事实矛盾）。
	//
	// 停滞中止（failed）会立即释放槽位，但 Hermes 允许真实结果在
	// 两秒宽限窗口内落地；超过窗口、手动停止或全局取消仍一律丢弃。
	if task.Status != SubAgentRunning {
		m.recoverStalledResultLocked(task, outcome, err)
		return
	}

	if err != nil {
		if ctx.Err() == context.Canceled {
			task.Status = SubAgentStopped
			return
		}
		task.Status = SubAgentFailed
		task.ErrorMessage = err.Error()
		return
	}

	task.Conclusion = outcome.Conclusion
	task.ToolUsage = outcome.ToolUsage
	if outcome.Conclusion == "" {
		task.Status = SubAgentFailed
		task.ErrorMessage = "子代理没有给出结论"
	} else {
		task.Status = SubAgentCompleted
	}
}

// Stop 终止一个仍在运行的任务；任务不存在或已结束时返回 false。
func (m *SubAgentTaskManager) Stop(taskID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok || task.Status != SubAgentRunning || task.cancel == nil {
		return false
	}
	task.stalledAt = time.Time{}
	task.cancel()
	task.Status = SubAgentStopped
	task.FinishedAt = float64(time.Now().UnixNano()) / 1e9
	// 看门狗一并停掉 ⇒ 不再留定时器（不误伤已结束的任务 ✓）。
	if task.watchdog != nil {
		task.watchdog.Stop()
	}
	return true
}

// CancelAll 运行时停止时终止全部后台任务。
func (m *SubAgentTaskManager) CancelAll() {
	m.mu.Lock()
	for _, task := range m.tasks {
		// 运行时停止是最终边界：即使尚在停滞宽限窗口内，也不得再恢复结果。
		task.stalledAt = time.Time{}
		if task.cancel != nil {
			task.cancel()
		}
		if task.Status == SubAgentRunning {
			task.Status = SubAgentStopped
			task.FinishedAt = float64(time.Now().UnixNano()) / 1e9
		}
		if task.watchdog != nil {
			task.watchdog.Stop()
		}
	}
	m.mu.Unlock()
}

// dropOldFinishedTasksLocked 只保留最近若干条已结束任务。
func (m *SubAgentTaskManager) dropOldFinishedTasksLocked() {
	const keep = 20
	finished := make([]*SubAgentTask, 0)
	for _, t := range m.tasks {
		if t.Status != SubAgentRunning {
			finished = append(finished, t)
		}
	}
	if len(finished) <= keep {
		return
	}
	sortTasksByStartedAt(finished)
	for _, t := range finished[:len(finished)-keep] {
		delete(m.tasks, t.TaskID)
	}
}

// ---- 辅助 ----

func sortTasksByStartedAt(tasks []*SubAgentTask) {
	// 简单插入排序，任务数通常很少。
	for i := 1; i < len(tasks); i++ {
		for j := i; j > 0 && tasks[j].StartedAt < tasks[j-1].StartedAt; j-- {
			tasks[j], tasks[j-1] = tasks[j-1], tasks[j]
		}
	}
}

func joinStrings(parts []string, sep string) string {
	if len(parts) == 0 {
		return ""
	}
	out := parts[0]
	for _, p := range parts[1:] {
		out += sep + p
	}
	return out
}
