package context

// 本文件移植 src/maisaka/context/history.py 的纯逻辑部分。
//
// 统一清理并排序工具调用与工具结果，保证发送给模型的工具协议配对完整。

// NormalizeStats 记录规范化过程中的清理统计。
type NormalizeStats struct {
	OrphanToolResults   int
	UnansweredToolCalls int
	MovedToolResults    int
	InvalidToolTurns    int
}

// DropLeadingOrphanToolResults 移除历史前缀中缺少对应 tool_call 的工具结果消息。
//
// 对应 Python 的 drop_leading_orphan_tool_results。返回 (保留历史, 移除数量)。
func DropLeadingOrphanToolResults(history []Message) ([]Message, int) {
	if len(history) == 0 {
		return history, 0
	}
	available := collectAvailableToolCallIDs(history)
	firstValid := 0
	for firstValid < len(history) {
		msg, ok := history[firstValid].(*ToolResultMessage)
		if !ok {
			break
		}
		if _, exists := available[msg.ToolCallID]; exists {
			break
		}
		firstValid++
	}
	if firstValid == 0 {
		return history, 0
	}
	return history[firstValid:], firstValid
}

// DropOrphanToolResults 移除窗口任意位置中缺少对应 tool_call 的工具结果消息。
//
// 对应 Python 的 drop_orphan_tool_results。返回 (保留历史, 移除数量)。
func DropOrphanToolResults(history []Message) ([]Message, int) {
	if len(history) == 0 {
		return history, 0
	}
	available := collectAvailableToolCallIDs(history)

	invalidTurnIDs := make(map[string]struct{})
	for _, msg := range history {
		if tr, ok := msg.(*ToolResultMessage); ok {
			if _, exists := available[tr.ToolCallID]; !exists {
				if tr.LogicalTurnID != "" {
					invalidTurnIDs[tr.LogicalTurnID] = struct{}{}
				}
			}
		}
	}

	filtered := make([]Message, 0, len(history))
	removed := 0
	for _, msg := range history {
		if turnID := LogicalTurnID(msg); turnID != "" {
			if _, invalid := invalidTurnIDs[turnID]; invalid {
				removed++
				continue
			}
		}
		if tr, ok := msg.(*ToolResultMessage); ok {
			if _, exists := available[tr.ToolCallID]; !exists {
				removed++
				continue
			}
		}
		filtered = append(filtered, msg)
	}
	return filtered, removed
}

// DropUnansweredToolCalls 移除缺少对应工具结果的 assistant tool_call。
//
// 对应 Python 的 drop_unanswered_tool_calls。pendingCallIDs 是本轮仍在等待的调用，
// 这些调用不算"未回答"，避免在请求构造期间误删。
func DropUnansweredToolCalls(history []Message, pendingCallIDs map[string]struct{}) ([]Message, int) {
	if len(history) == 0 {
		return history, 0
	}
	answered := make(map[string]struct{})
	for _, msg := range history {
		if tr, ok := msg.(*ToolResultMessage); ok {
			answered[tr.ToolCallID] = struct{}{}
		}
	}

	unanswered := make(map[string]struct{})
	for _, msg := range history {
		mo, ok := msg.(*ModelOutputMessage)
		if !ok {
			continue
		}
		for _, call := range mo.ToolCalls() {
			if call.CallID == "" {
				continue
			}
			if _, ok := answered[call.CallID]; ok {
				continue
			}
			if _, pending := pendingCallIDs[call.CallID]; pending {
				continue
			}
			unanswered[call.CallID] = struct{}{}
		}
	}
	if len(unanswered) == 0 {
		return history, 0
	}

	invalidTurnIDs := make(map[string]struct{})
	for _, msg := range history {
		mo, ok := msg.(*ModelOutputMessage)
		if !ok {
			continue
		}
		for _, call := range mo.ToolCalls() {
			if _, bad := unanswered[call.CallID]; bad {
				if mo.Item.Meta.LogicalTurnID != "" {
					invalidTurnIDs[mo.Item.Meta.LogicalTurnID] = struct{}{}
				}
			}
		}
	}

	filtered := make([]Message, 0, len(history))
	removed := 0
	for _, msg := range history {
		if turnID := LogicalTurnID(msg); turnID != "" {
			if _, bad := invalidTurnIDs[turnID]; bad {
				removed++
				continue
			}
		}
		if mo, ok := msg.(*ModelOutputMessage); ok {
			drop := false
			for _, call := range mo.ToolCalls() {
				if _, bad := unanswered[call.CallID]; bad {
					drop = true
					break
				}
			}
			if drop {
				removed++
				continue
			}
		}
		filtered = append(filtered, msg)
	}
	return filtered, removed
}

// NormalizeToolResultOrder 把被其他消息隔开的 tool 结果移动到对应 assistant tool_calls 后面。
//
// 对应 Python 的 normalize_tool_result_order。返回 (规范化历史, 移动数量)。
func NormalizeToolResultOrder(history []Message) ([]Message, int) {
	if len(history) == 0 {
		return history, 0
	}
	consumed := make(map[int]struct{})
	normalized := make([]Message, 0, len(history))
	moved := 0

	for index := 0; index < len(history); index++ {
		if _, done := consumed[index]; done {
			continue
		}
		msg := history[index]
		mo, ok := msg.(*ModelOutputMessage)
		if !ok {
			normalized = append(normalized, msg)
			continue
		}

		// 收集连续的模型输出条目。
		outputIndexes := make([]int, 0, 1)
		cursor := index
		for cursor < len(history) {
			if _, done := consumed[cursor]; done {
				cursor++
				continue
			}
			if _, isOutput := history[cursor].(*ModelOutputMessage); !isOutput {
				break
			}
			outputIndexes = append(outputIndexes, cursor)
			cursor++
		}

		var toolCalls []ToolCall
		for _, oi := range outputIndexes {
			consumed[oi] = struct{}{}
			outMsg := history[oi].(*ModelOutputMessage)
			normalized = append(normalized, outMsg)
			toolCalls = append(toolCalls, outMsg.ToolCalls()...)
		}
		_ = mo

		appendedResults := 0
		for _, call := range toolCalls {
			callID := trimSpace(call.CallID)
			if callID == "" {
				continue
			}
			matchIndex := findToolResultIndex(history, callID, outputIndexes[0]+1, consumed)
			if matchIndex < 0 {
				continue
			}
			consumed[matchIndex] = struct{}{}
			normalized = append(normalized, history[matchIndex])
			expected := outputIndexes[0] + len(outputIndexes) + appendedResults
			if matchIndex != expected {
				moved++
			}
			appendedResults++
		}
	}

	if moved <= 0 {
		return history, 0
	}
	return normalized, moved
}

// NormalizeToolCallResultPairs 统一清理并排序工具调用与工具结果。
//
// 对应 Python 的 normalize_tool_call_result_pairs。
func NormalizeToolCallResultPairs(history []Message, pendingCallIDs map[string]struct{}) ([]Message, NormalizeStats) {
	var stats NormalizeStats
	processed, orphan := DropOrphanToolResults(history)
	stats.OrphanToolResults = orphan

	processed, unanswered := DropUnansweredToolCalls(processed, pendingCallIDs)
	stats.UnansweredToolCalls = unanswered

	processed, moved := NormalizeToolResultOrder(processed)
	stats.MovedToolResults = moved

	return processed, stats
}

// CollectToolTurnAnchorIndices 定位每个工具轮次之前最近的 user 上下文索引。
//
// 对应 Python 的 collect_tool_turn_anchor_indices。
func CollectToolTurnAnchorIndices(history []Message, logicalTurnIDs map[string]struct{}) map[string]int {
	firstTurnIndex := make(map[string]int)
	for index, msg := range history {
		turnID := LogicalTurnID(msg)
		if turnID == "" {
			continue
		}
		if _, wanted := logicalTurnIDs[turnID]; !wanted {
			continue
		}
		if _, seen := firstTurnIndex[turnID]; !seen {
			firstTurnIndex[turnID] = index
		}
	}

	anchors := make(map[string]int)
	for turnID, firstIndex := range firstTurnIndex {
		for index := firstIndex - 1; index >= 0; index-- {
			if history[index].Role() == RoleUser {
				anchors[turnID] = index
				break
			}
		}
	}
	return anchors
}

// ---- 内部辅助 ----

func collectAvailableToolCallIDs(history []Message) map[string]struct{} {
	out := make(map[string]struct{})
	for _, msg := range history {
		mo, ok := msg.(*ModelOutputMessage)
		if !ok {
			continue
		}
		for _, call := range mo.ToolCalls() {
			if call.CallID != "" {
				out[call.CallID] = struct{}{}
			}
		}
	}
	return out
}

func findToolResultIndex(history []Message, callID string, start int, consumed map[int]struct{}) int {
	for index := start; index < len(history); index++ {
		if _, done := consumed[index]; done {
			continue
		}
		tr, ok := history[index].(*ToolResultMessage)
		if !ok {
			continue
		}
		if tr.ToolCallID == callID {
			return index
		}
	}
	return -1
}
