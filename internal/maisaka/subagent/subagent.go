// Package subagent 移植 src/maisaka/subagent_tasks 与 builtin_tool/subagent 的执行逻辑，
// 提供后台子代理任务的管理入口。
//
// 这里复用 internal/maisaka 顶层的 SubAgentTaskManager，本包提供更聚焦的运行入口
// 与子代理多轮循环的纯调度逻辑，便于测试。
package subagent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/contracts"
)

// MaxRounds 同步运行时子代理最多进行的模型请求轮数。
const MaxRounds = 5

// BackgroundMaxRounds 后台运行时的轮数上限。
const BackgroundMaxRounds = 20

// ToolResultMaxChars 子代理上下文里单条工具结果的上限。
const ToolResultMaxChars = 20000

// ContextMessageLimit 子代理内部上下文按条数计的窗口。
const ContextMessageLimit = 60

// SystemPrompt 是子代理的系统提示词，对应 SUBAGENT_SYSTEM_PROMPT。
const SystemPrompt = "你是一个被派发任务的子代理。派发者看不到你的工作过程，只会收到你最后一条不带工具调用的文字。\n工作方式：\n1. 任务说明就是你知道的全部背景，不要假设任何没有写出来的信息。\n2. 用提供的工具查清楚需要的事实；互不依赖的调用可以一次并行发出。\n3. 工具返回无结果或失败时换一种查法，确实查不到就如实说明，不要编造。\n4. 查清后直接输出结论：先给答案，再列出支撑它的关键事实；派发者后续可能用到的 id、链接、路径、版本号原样保留。\n5. 你不能向任何人发言，也不能把任务再派发出去。结论控制在 800 字以内。"

// FinalRoundHint 是最后一轮的提示。
const FinalRoundHint = "可用的轮数已经用完，这一轮不能再调用工具。请根据已经拿到的结果直接给出结论，没有查清的部分如实说明。"

// RoundResult 是子代理一轮模型请求的结果。
type RoundResult struct {
	Content   string
	ToolCalls []ToolCall
}

// ToolCall 是子代理内部的一次工具调用。
type ToolCall struct {
	CallID   string
	FuncName string
	Args     map[string]any
}

// ToolExecutor 执行单个工具调用。
type ToolExecutor func(ctx context.Context, call ToolCall) (string, bool, error)

// ModelCaller 发起一次子代理模型请求。
type ModelCaller func(ctx context.Context, history []string, toolsAvailable bool) (RoundResult, error)

// RunRounds 在独立上下文里多轮运行子代理，直到它给出结论或用完轮数。
//
// 对应 Python 的 _run_sub_agent_rounds。返回结论与工具使用统计。
// history 初始包含任务说明文本；每轮追加模型输出与工具结果。
//
// 三条健壮性保证：
//   - **上下文取消**：ctx 被取消后立刻收尾，不再发起新的模型请求，
//     结论里明确说明"已取消"（调用方据此知道是被中止而非出错）；
//   - **panic 隔离**：模型调用或工具执行里的 panic 不会打穿调用方
//     （子代理跑在主会话的关键路径上，一个 panic 不该拖垮整个 bot）；
//   - **工具失败不中断**：单个工具出错只影响该次调用，其余照常。
func RunRounds(ctx context.Context, task string, maxRounds int, caller ModelCaller, executor ToolExecutor) (string, map[string]int) {
	history := []string{task}
	toolUsage := map[string]int{}
	conclusion := ""

	// 进展汇报器（可选）：存在时把「轮次 / 工具」进展报给监督者，
	// 监督者据此判断子代理是不是**卡住不动**了（停滞检测 ✓）。
	// 没有汇报器（例如复盘/自审路径）⇒ 汇报被跳过，行为与从前一致 ✓。
	reporter := ProgressReporterFrom(ctx)

	for round := 0; round <= maxRounds; round++ {
		// 上下文已取消：立刻收尾，不再发起新的模型请求。
		if err := ctx.Err(); err != nil {
			conclusion = fmt.Sprintf("子代理运行已取消：%s", err.Error())
			break
		}
		isFinal := round == maxRounds
		if isFinal {
			history = append(history, FinalRoundHint)
		}
		if reporter != nil {
			reporter.RoundStart(round)
		}
		result, err := callModelSafely(ctx, history, !isFinal, caller)
		if reporter != nil {
			reporter.RoundEnd(round)
		}
		if err != nil {
			// 取消要单独标识：调用方靠它区分"被中止"与"真出错"。
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				conclusion = fmt.Sprintf("子代理运行已取消：%s", err.Error())
			} else {
				conclusion = fmt.Sprintf("子代理运行出错：%s", err.Error())
			}
			break
		}
		if len(result.ToolCalls) == 0 || isFinal {
			// ⚠️ **结论离开子进程前必须脱敏** ✓ ——
			// Hermes 明确要求（`tools/delegation_redaction.py:6-13` ✓）：
			// 子代理的产出可能**原样**包含它读到的凭据（技能正文 ✓、笔记 ✓、工具输出 ✓）⇒
			// 不脱敏就进主上下文 ⇒ 凭据进了**模型的上下文** ✗✗。
			conclusion = contracts.RedactSensitive(strings.TrimSpace(result.Content))
			break
		}
		history = append(history, result.Content)
		for _, call := range result.ToolCalls {
			toolUsage[call.FuncName]++
			if reporter != nil {
				reporter.ToolStart(call.FuncName)
			}
			content, _, execErr := execToolSafely(ctx, call, executor)
			if reporter != nil {
				reporter.ToolEnd(call.FuncName)
			}
			if execErr != nil {
				content = fmt.Sprintf("工具 %s 执行失败：%s", call.FuncName, execErr.Error())
			}
			if len([]rune(content)) > ToolResultMaxChars {
				content = string([]rune(content)[:ToolResultMaxChars])
			}
			history = append(history, content)
		}
	}
	return conclusion, toolUsage
}

// callModelSafely 调用模型并把 panic 转成 error。
//
// 子代理跑在主会话的关键路径上：模型客户端或工具实现里的 panic
// 不应该打穿调用方（整个 bot 进程）。
func callModelSafely(ctx context.Context, history []string, toolsAvailable bool, caller ModelCaller) (result RoundResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			result = RoundResult{}
			err = fmt.Errorf("子代理模型调用 panic：%v", r)
		}
	}()
	return caller(ctx, history, toolsAvailable)
}

// execToolSafely 执行工具并把 panic 转成 error。
func execToolSafely(ctx context.Context, call ToolCall, executor ToolExecutor) (content string, ok bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			content = ""
			ok = false
			err = fmt.Errorf("工具 %s panic：%v", call.FuncName, r)
		}
	}()
	return executor(ctx, call)
}
