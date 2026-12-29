package wzai

// 本文件把 *SubAgentTaskManager 适配成 tools.SubAgentTaskHandle，
// 让 tools 层的 subagent / subagent_status / subagent_stop 工具能真正
// 操作后台任务表。
//
// ⚠️ 为什么在父包做适配、而不是让 tools 反向 import wzai：
// wzai 已经 import tools（RuntimeContext 在那里），反向 import 会形成
// 循环依赖（wzai → tools → wzai）。所以接口定义在 tools 包，
// 实现在这里 —— 与既有的 SubAgentRunner 同一套路。

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/wzai/tools"
)

// 后台委派相关的错误。
var (
	errSubAgentTasksUnavailable  = errors.New("后台子代理任务表不可用")
	errSubAgentRunnerUnavailable = errors.New("子代理运行器不可用")
)

// subAgentTaskHandle 把 *SubAgentTaskManager 适配成 tools.SubAgentTaskHandle。
type subAgentTaskHandle struct {
	mgr *SubAgentTaskManager
}

// newSubAgentTaskHandle 构造后台任务表句柄。
func newSubAgentTaskHandle(mgr *SubAgentTaskManager) tools.SubAgentTaskHandle {
	if mgr == nil {
		return nil
	}
	return &subAgentTaskHandle{mgr: mgr}
}

var _ tools.SubAgentTaskHandle = (*subAgentTaskHandle)(nil)

// Start 登记一个后台子代理任务并立即返回任务 id。
//
// taskID 为空时由管理器分配（subagent-N）。
// onFinished 是**完成回调**：任务正常跑完并给出结论时被调用一次；
// 任务失败或被终止时**不调用**（被终止的任务不回灌结论）。
func (h *subAgentTaskHandle) Start(
	parentCtx context.Context,
	taskID, description string,
	grantedTools []string,
	runner tools.SubAgentRunner,
	onFinished func(taskID, conclusion string),
) (string, error) {
	if h == nil || h.mgr == nil {
		return "", errSubAgentTasksUnavailable
	}
	if runner == nil {
		return "", errSubAgentRunnerUnavailable
	}
	// 并发上限：同一会话里同时跑的后台子代理有上限，
	// 否则模型连续派活会把机器的 goroutine 与模型额度一起打爆。
	if h.mgr.RunningCount() >= tools.SubagentMaxRunningTasks {
		return "", errors.New("同时运行的后台子代理已达上限，请等已有任务结束再派新的")
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		taskID = h.mgr.AllocateTaskID()
	}

	// 把 tools 层的执行器包成管理器要的形状，并在 ctx 上标记
	//「本次是后台运行 + 任务 id」——宿主据此决定要不要把结论送回会话。
	wrapped := SubAgentRunnerFunc(func(ctx context.Context, task *SubAgentTask) (SubAgentOutcome, error) {
		bgCtx := tools.WithBackgroundSubagent(ctx, task.TaskID)
		outcome, err := runner.Run(bgCtx, description, grantedTools)
		return SubAgentOutcome{
			Conclusion: outcome.Conclusion,
			ToolUsage:  outcome.ToolUsage,
		}, err
	})

	callback := SubAgentFinishedCallback(func(task *SubAgentTask) {
		if onFinished == nil || task == nil {
			return
		}
		// 用 Get 取**带锁的快照**再读状态：直接读 task.Status 会与
		// Stop() 的并发写竞争（-race 会报）。
		snapshot, ok := h.mgr.Get(task.TaskID)
		if !ok {
			return
		}
		// 只有**正常完成且有结论**才回灌：失败的任务没有结论，
		// 被终止的任务按约定**不再回灌**结论。
		if snapshot.Status != SubAgentCompleted {
			return
		}
		conclusion := strings.TrimSpace(snapshot.Conclusion)
		if conclusion == "" {
			return
		}
		onFinished(snapshot.TaskID, conclusion)
	})

	h.mgr.StartWithContext(parentCtx, taskID, description, grantedTools, wrapped, callback)
	return taskID, nil
}

// Get 返回任务快照。
func (h *subAgentTaskHandle) Get(taskID string) (tools.SubAgentTaskInfo, bool) {
	if h == nil || h.mgr == nil {
		return tools.SubAgentTaskInfo{}, false
	}
	task, ok := h.mgr.Get(taskID)
	if !ok {
		return tools.SubAgentTaskInfo{}, false
	}
	return subAgentTaskInfoOf(task, float64(time.Now().UnixNano())/1e9), true
}

// List 返回全部任务快照（按启动顺序）。
func (h *subAgentTaskHandle) List() []tools.SubAgentTaskInfo {
	if h == nil || h.mgr == nil {
		return nil
	}
	tasks := h.mgr.ListTasks()
	out := make([]tools.SubAgentTaskInfo, 0, len(tasks))
	now := float64(time.Now().UnixNano()) / 1e9
	for _, task := range tasks {
		out = append(out, subAgentTaskInfoOf(task, now))
	}
	return out
}

// Stop 终止一个仍在运行的任务。
func (h *subAgentTaskHandle) Stop(taskID string) bool {
	if h == nil || h.mgr == nil {
		return false
	}
	return h.mgr.Stop(taskID)
}

// subAgentTaskInfoOf 把内部任务快照转成工具层可见的快照。
func subAgentTaskInfoOf(task *SubAgentTask, now float64) tools.SubAgentTaskInfo {
	if task == nil {
		return tools.SubAgentTaskInfo{}
	}
	return tools.SubAgentTaskInfo{
		TaskID:       task.TaskID,
		Description:  task.Description,
		Status:       tools.SubAgentTaskStatus(task.Status),
		Conclusion:   task.Conclusion,
		ErrorMessage: task.ErrorMessage,
		ToolUsage:    task.ToolUsage,
		ElapsedSec:   task.ElapsedSeconds(now),
	}
}
