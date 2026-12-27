package context

// 本文件移植 src/maisaka/context/post_processor.py。
//
// 在每轮结束后统一执行历史裁切与清理：消费一次性参考消息、规范化工具调用链、
// 达到上下文条数上限时保留连续历史前缀（至少保留最近五条真实聊天消息）。

// TrimTargetRatio 达到配置的上下文条数即触发裁切，保留目标按配置条数计算。
const TrimTargetRatio = 0.2

// MinRetainedChatMessages 裁切时至少保留的真实聊天消息数。
const MinRetainedChatMessages = 5

// PostProcessResult 是历史后处理结果，对应 HistoryPostProcessResult。
type PostProcessResult struct {
	History               []Message
	RemovedMessages       []Message
	RemovedCount          int
	ChangedCount          int
	RemainingContextCount int
}

// ProcessChatHistoryAfterCycle 在每轮结束后统一执行历史裁切与清理。
//
// 对应 Python 的 process_chat_history_after_cycle。
func ProcessChatHistoryAfterCycle(history []Message, maxContextSize int, pendingCallIDs map[string]struct{}, consumeReferences bool) PostProcessResult {
	processed := make([]Message, 0, len(history))
	oneShotRemoved := 0
	for _, msg := range history {
		if consumeReferences && !msg.ConsumeOnce() {
			oneShotRemoved++
			continue
		}
		processed = append(processed, msg)
	}

	processed, normalizedRemoved, moved := normalizeHistoryStructure(processed, pendingCallIDs)
	remaining := countContext(processed)

	compactRemoved := 0
	var removedMessages []Message
	if remaining >= maxContextSize {
		target := maxInt(MinRetainedChatMessages, int(float64(maxContextSize)*TrimTargetRatio))
		processed, removedMessages = trimHistoryToContextTarget(processed, target, pendingCallIDs)
		var removedAfterTrim, movedAfter int
		processed, removedAfterTrim, movedAfter = normalizeHistoryStructure(processed, pendingCallIDs)
		compactRemoved = len(removedMessages) + removedAfterTrim
		moved += movedAfter
	}

	remaining = countContext(processed)
	removedCount := oneShotRemoved + normalizedRemoved + compactRemoved
	changedCount := removedCount + moved
	return PostProcessResult{
		History:               processed,
		RemovedMessages:       removedMessages,
		RemovedCount:          removedCount,
		ChangedCount:          changedCount,
		RemainingContextCount: remaining,
	}
}

// normalizeHistoryStructure 规范化历史消息结构，保证工具调用链符合 LLM 消息协议。
func normalizeHistoryStructure(history []Message, pendingCallIDs map[string]struct{}) ([]Message, int, int) {
	processed, stats := NormalizeToolCallResultPairs(history, pendingCallIDs)
	processed, leadingOrphan := DropLeadingOrphanToolResults(processed)
	removed := stats.OrphanToolResults + stats.UnansweredToolCalls + stats.InvalidToolTurns + leadingOrphan
	return processed, removed, stats.MovedToolResults
}

// trimHistoryToContextTarget 选择连续历史前缀，保留最近五条真实聊天消息、
// 最近用户回合和未完成的工具调用。
//
// 对应 Python 的 _trim_history_to_context_target。
func trimHistoryToContextTarget(history []Message, targetContextCount int, pendingCallIDs map[string]struct{}) ([]Message, []Message) {
	remainingCount := 0
	for _, msg := range history {
		if msg.CountInContext() {
			remainingCount++
		}
	}
	if remainingCount <= targetContextCount {
		return history, nil
	}

	turnIndexes := make(map[string][]int)
	toolTurnIDs := collectToolTurnIDs(history)

	// call_id -> 逻辑轮次（用于媒体消息）
	mediaTurnIDs := make(map[string]string)
	for _, msg := range history {
		mo, ok := msg.(*ModelOutputMessage)
		if !ok {
			continue
		}
		turnID := LogicalTurnID(mo)
		if _, isTool := toolTurnIDs[turnID]; !isTool {
			continue
		}
		for _, call := range mo.ToolCalls() {
			mediaTurnIDs[call.CallID] = turnID
		}
	}

	protectedStart := maxInt(0, len(history)-1)
	chatMessageIndices := make([]int, 0)
	for index, msg := range history {
		if msg.CountInContext() {
			chatMessageIndices = append(chatMessageIndices, index)
			protectedStart = index
		}
		turnID := ""
		if media, ok := msg.(*ToolResultMediaMessage); ok {
			turnID = mediaTurnIDs[media.ToolCallID]
		} else {
			turnID = LogicalTurnID(msg)
		}
		if _, isTool := toolTurnIDs[turnID]; isTool {
			turnIndexes[turnID] = append(turnIndexes[turnID], index)
		}
	}

	// 用户与麦麦实际收发的消息合计至少保留五条。
	if len(chatMessageIndices) > 0 {
		idx := chatMessageIndices[maxInt(0, len(chatMessageIndices)-MinRetainedChatMessages)]
		protectedStart = minInt(protectedStart, idx)
	}

	anchors := CollectToolTurnAnchorIndices(history, toolTurnIDs)
	type span struct{ start, end int }
	spans := make([]span, 0, len(turnIndexes))
	for turnID, indexes := range turnIndexes {
		start := indexes[0]
		if anchor, ok := anchors[turnID]; ok && anchor < start {
			start = anchor
		}
		spans = append(spans, span{start: start, end: indexes[len(indexes)-1] + 1})
	}

	// user 消息触发的工具调用不能在裁切点两侧拆开。
	for index, msg := range history {
		mo, ok := msg.(*ModelOutputMessage)
		if !ok {
			continue
		}
		for _, call := range mo.ToolCalls() {
			if _, pending := pendingCallIDs[call.CallID]; !pending {
				continue
			}
			turnID := LogicalTurnID(mo)
			start := index
			if anchor, ok := anchors[turnID]; ok {
				start = anchor
			}
			protectedStart = minInt(protectedStart, start)
			break
		}
	}

	boundary := 0
	for candidate := 1; candidate <= protectedStart; candidate++ {
		msg := history[candidate-1]
		if _, isSummary := msg.(*ContextSummaryMessage); !isSummary {
			if msg.CountInContext() {
				remainingCount--
			}
		}
		insideSpan := false
		for _, s := range spans {
			if s.start < candidate && candidate < s.end {
				insideSpan = true
				break
			}
		}
		if insideSpan {
			continue
		}
		boundary = candidate
		if remainingCount <= targetContextCount {
			break
		}
	}

	removed := make([]Message, 0, boundary)
	kept := make([]Message, 0, len(history)-boundary)
	for i, msg := range history {
		if i < boundary {
			if _, isSummary := msg.(*ContextSummaryMessage); !isSummary {
				removed = append(removed, msg)
				continue
			}
		}
		kept = append(kept, msg)
	}
	return kept, removed
}

// collectToolTurnIDs 收集至少包含一次 function call/output 的逻辑工具轮次。
func collectToolTurnIDs(history []Message) map[string]struct{} {
	out := make(map[string]struct{})
	for _, msg := range history {
		switch v := msg.(type) {
		case *ModelOutputMessage:
			turnID := LogicalTurnID(v)
			if turnID != "" && len(v.ToolCalls()) > 0 {
				out[turnID] = struct{}{}
			}
		case *ToolResultMessage:
			if v.LogicalTurnID != "" {
				out[v.LogicalTurnID] = struct{}{}
			}
		}
	}
	return out
}

func countContext(history []Message) int {
	n := 0
	for _, msg := range history {
		if msg.CountInContext() {
			n++
		}
	}
	return n
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
