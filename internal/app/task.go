package app

// 本文件实现“宿主直接派活”入口：不经过聊天循环，直接以子代理方式执行任务。
//
// 与聊天里的 subagent 工具共用同一套子代理执行器（makeSubagentRunner），
// 因此同样具备：独立 LLM 会话、工具白名单、审批门、结论回收。
// 供 pkg/agent.RunTask（wzai human 插件的 /human task 命令）使用。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/maisaka"
	"github.com/maibot/maibot/internal/maisaka/tools"
)

// runTask 同步执行一个子代理任务并返回结论。
func (w *wiring) runTask(ctx context.Context, task string, toolNames []string) (string, error) {
	task = strings.TrimSpace(task)
	if task == "" {
		return "", fmt.Errorf("任务描述不能为空")
	}
	runner := w.taskRunner()
	if runner == nil {
		return "", fmt.Errorf("子代理执行器未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	granted := w.grantedTaskTools(toolNames)

	type outcome struct {
		text string
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		// 子代理带着完整工具集（含命令执行、电脑沙盒），panic 的可能性不为零。
		// goroutine 里未捕获的 panic 会**直接终止整个进程**，
		// 所以这里兜住并转成普通错误返回。
		var out outcome
		defer func() {
			if r := recover(); r != nil {
				out = outcome{err: fmt.Errorf("子代理执行 panic: %v", r)}
			}
			// 只在这里发送一次：缓冲区只有 1，重复发送会把 goroutine 卡死。
			done <- out
		}()
		res, err := runner.Run(ctx, task, granted)
		if err != nil {
			out.err = err
			return
		}
		out.text = res.Conclusion
	}()

	select {
	case res := <-done:
		if res.err != nil {
			return "", res.err
		}
		return res.text, nil
	case <-ctx.Done():
		return "", fmt.Errorf("任务已取消: %w", ctx.Err())
	}
}

// grantedTaskTools 计算本次任务可用的工具白名单。
//
// toolNames 为空时使用默认集（查询类 + 电脑沙盒工具），
// 显式传入时过滤掉禁止工具（防止子代理再开子代理等）。
func (w *wiring) grantedTaskTools(toolNames []string) []string {
	defaults := []string{
		"query_memory", "note_search", "note_add",
		"skill_list", "skill_view",
		"run_command", "read_file", "write_file", "list_dir", "search_files",
	}
	if len(toolNames) == 0 {
		return defaults
	}
	out := make([]string, 0, len(toolNames))
	for _, name := range toolNames {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, forbidden := tools.SubagentForbiddenTools[name]; forbidden {
			continue
		}
		out = append(out, name)
	}
	if len(out) == 0 {
		return defaults
	}
	return out
}

// runTaskWithTimeout 是带默认超时的 runTask 包装（长任务上限 10 分钟）。
func (w *wiring) runTaskWithTimeout(parent context.Context, task string, toolNames []string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Minute)
	defer cancel()
	return w.runTask(ctx, task, toolNames)
}

// taskRunner 返回（惰性构造）宿主派活用的子代理执行器。
//
// 与聊天内 subagent 工具共用 makeSubagentRunner，但会话 ID 固定为
// "host.task"，结论不进入任何会话的延迟队列（由调用方直接读取）。
// reviewSession 对某个会话发起一次复盘（独立审查子代理）。
//
// 对应 Hermes 的 /review：审查者独立运行，结论通过延迟队列回到会话。
func (w *wiring) reviewSession(ctx context.Context, sessionID, focus string) (string, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", fmt.Errorf("会话 ID 为空")
	}
	v, ok := w.liveRuntimes.Load(sessionID)
	if !ok {
		return "", fmt.Errorf("会话 %s 尚未激活，无法复盘", sessionID)
	}
	rt, ok := v.(*maisaka.Runtime)
	if !ok || rt == nil {
		return "", fmt.Errorf("会话 %s 尚未激活，无法复盘", sessionID)
	}
	result, err := rt.StartReview(ctx, focus)
	if err != nil {
		return "", err
	}
	return result.Note, nil
}

func (w *wiring) taskRunner() tools.SubAgentRunner {
	w.subagentRunnerOnce.Do(func() {
		if w.llm == nil {
			return
		}
		w.subagentRunner = makeSubagentRunner(w.llm, w.subagentTools(), subagentEnv{
			sessionID:     "host.task",
			computerTools: w.computerToolMapRaw(),
			approver:      w.approvalGate,
			skills:        tools.SkillServiceAdapter{Svc: w.skillSvc},
		}, nil)
	})
	return w.subagentRunner
}
