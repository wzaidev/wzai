package maisaka

// 本文件移植 src/maisaka/chat_loop_service.py 的上下文消息选择逻辑。
//
// select_llm_context_messages 是纯逻辑：从历史中选择本轮发给模型的消息，
// 保留工具调用/结果配对、常驻参考消息、最近真实消息。

import (
	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

// ContextSelectionStabilityRatio 上下文选择缓存稳定性比例。
const ContextSelectionStabilityRatio = 2.0

// SelectLLMContextMessages 选择 LLM 上下文消息。
//
// 对应 Python 的 select_llm_context_messages。返回 (选中历史, 选择原因)。
func SelectLLMContextMessages(history []maisakaCtx.Message, maxContextSize int, isGroupChat bool) ([]maisakaCtx.Message, string) {
	if len(history) == 0 {
		return history, "历史为空"
	}
	if maxContextSize <= 0 {
		maxContextSize = 30
	}

	// 计入上下文的真实消息数。
	counted := 0
	for _, msg := range history {
		if msg.CountInContext() {
			counted++
		}
	}
	if counted <= maxContextSize {
		return history, "历史未超限，全部保留"
	}

	// 超限时从头部裁切：保留最近 maxContextSize 条计入上下文的消息 + 常驻参考。
	target := maxContextSize
	if target < 5 {
		target = 5
	}

	// 从尾部向前数计入上下文的消息，找到裁切边界。
	kept := 0
	boundary := len(history)
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].CountInContext() {
			kept++
		}
		if kept >= target {
			boundary = i
			break
		}
	}

	// 保留 boundary 之后的消息，以及 boundary 之前的常驻参考消息（如 ContextSummaryMessage）。
	out := make([]maisakaCtx.Message, 0, len(history)-boundary+1)
	for i, msg := range history {
		if i >= boundary {
			out = append(out, msg)
			continue
		}
		if _, isSummary := msg.(*maisakaCtx.ContextSummaryMessage); isSummary {
			out = append(out, msg)
		}
	}
	return out, "按上下文窗口裁切"
}

// NormalizeHistoryForRequest 规范化历史，保证工具调用链配对完整。
//
// 对应 Python 的 _normalize_history_structure。
func NormalizeHistoryForRequest(history []maisakaCtx.Message, pendingCallIDs map[string]struct{}) ([]maisakaCtx.Message, maisakaCtx.NormalizeStats) {
	return maisakaCtx.NormalizeToolCallResultPairs(history, pendingCallIDs)
}
