package maisaka

// 本文件验证"工具结果延迟注入"语义（对应 Hermes async_delegation 的
// "结果只作为新回合出现，绝不中途注入"）：
//   - 本轮工具结果不进历史；
//   - 下一轮开始时合并成一条 "[上一轮工具结果]" 系统消息；
//   - 队列有界，丢弃最旧并计数；
//   - 格式化带工具名 + 截断正文 + 总字数上限。

import (
	"strings"
	"testing"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

// historyText 把历史拼成可断言的大字符串。
func historyText(rt *Runtime) string {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	parts := make([]string, 0, len(rt.chatHistory))
	for _, m := range rt.chatHistory {
		parts = append(parts, m.ProcessedPlainText())
	}
	return strings.Join(parts, "\n---\n")
}

// TestMidTurnResultsNotInHistory 验证本轮工具结果不会中途进历史。
func TestMidTurnResultsNotInHistory(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1", Platform: "test"})

	rt.appendToolResultToHistory("query_memory", "本轮工具输出-不应立刻出现")

	if got := historyText(rt); strings.Contains(got, "本轮工具输出-不应立刻出现") {
		t.Fatalf("工具结果不应在本轮进入历史，实际历史 %q", got)
	}
	if rt.PendingToolResultCount() != 1 {
		t.Fatalf("结果应进入延迟队列，实际 %d", rt.PendingToolResultCount())
	}
}

// TestDrainAppendsSystemMessageNextTurn 验证下一轮开始时结果以 system 消息出现。
func TestDrainAppendsSystemMessageNextTurn(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1", Platform: "test"})
	rt.appendToolResultToHistory("query_memory", "上轮的检索结果")

	// 模拟下一轮开始：drain + append。
	deferred := rt.drainPendingToolResults()
	if deferred == "" {
		t.Fatal("下一轮应取到延迟结果")
	}
	rt.appendSystemHistory(deferred)

	rt.mu.RLock()
	history := rt.chatHistory
	rt.mu.RUnlock()
	if len(history) != 1 {
		t.Fatalf("应追加 1 条系统消息，实际 %d", len(history))
	}
	if history[0].Role() != maisakaCtx.RoleSystem {
		t.Fatalf("延迟结果必须是 system 角色，实际 %s", history[0].Role())
	}
	text := history[0].ProcessedPlainText()
	if !strings.Contains(text, deferredResultHeader) {
		t.Fatalf("应带固定表头 %q，实际 %q", deferredResultHeader, text)
	}
	if !strings.Contains(text, "query_memory") {
		t.Fatalf("应带工具名，实际 %q", text)
	}
	if !strings.Contains(text, "上轮的检索结果") {
		t.Fatalf("应带结果正文，实际 %q", text)
	}
	if rt.PendingToolResultCount() != 0 {
		t.Fatal("drain 后队列应为空")
	}
}

// TestDeferredQueueBoundedDropsOldest 验证队列上限与丢最旧。
func TestDeferredQueueBoundedDropsOldest(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1", Platform: "test"})
	total := maxPendingToolResults + 5
	for i := 0; i < total; i++ {
		rt.appendToolResultToHistory("tool", "结果-"+itoaMaisaka(i))
	}
	if got := rt.PendingToolResultCount(); got != maxPendingToolResults {
		t.Fatalf("队列应保持上限 %d，实际 %d", maxPendingToolResults, got)
	}
	if got := rt.DroppedToolResults(); got != 5 {
		t.Fatalf("应丢弃 5 条，实际 %d", got)
	}
	// 最早的具体结果应已被丢弃。
	out := rt.drainPendingToolResults()
	if strings.Contains(out, "结果-0\n") || strings.Contains(out, "\n结果-0") {
		t.Fatalf("最旧结果应被丢弃，实际 %q", out)
	}
	// 最新的应保留。
	last := "结果-" + itoaMaisaka(total-1)
	if !strings.Contains(out, last) {
		t.Fatalf("最新结果应保留（%s），实际 %q", last, out)
	}
}

// TestSubagentResultTagAndQueuePath 验证子代理结论打标并走同一延迟队列。
func TestSubagentResultTagAndQueuePath(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1", Platform: "test"})
	rt.QueueSubagentResult("subagent-7", "子代理查到了三份资料")

	if rt.PendingToolResultCount() != 1 {
		t.Fatalf("子代理结论应入队，实际 %d", rt.PendingToolResultCount())
	}
	out := rt.drainPendingToolResults()
	if !strings.Contains(out, subagentResultTag) {
		t.Fatalf("应带子代理标记 %q，实际 %q", subagentResultTag, out)
	}
	if !strings.Contains(out, "subagent-7") {
		t.Fatalf("应带任务 id，实际 %q", out)
	}
	if !strings.Contains(out, "子代理查到了三份资料") {
		t.Fatalf("应带结论正文，实际 %q", out)
	}
}

// TestDeferredFormattingTruncatesContent 验证单条正文截断与工具名。
func TestDeferredFormattingTruncatesContent(t *testing.T) {
	items := []pendingToolResult{
		{Tag: deferredResultHeader, ToolName: "run_command", Content: strings.Repeat("x", maxDeferredItemRunes+100)},
	}
	out := formatPendingResults(items)
	if !strings.Contains(out, "run_command") {
		t.Fatalf("应是带工具名，实际 %q", out)
	}
	if !strings.Contains(out, "(已截断)") {
		t.Fatal("超长正文应被截断")
	}
	if len([]rune(out)) > maxDeferredResultRunes {
		t.Fatalf("总长应不超过 %d，实际 %d", maxDeferredResultRunes, len([]rune(out)))
	}
}

// TestDeferredFormattingTotalCapDropsOldest 验证总字数上限丢弃最旧并注明。
func TestDeferredFormattingTotalCapDropsOldest(t *testing.T) {
	items := make([]pendingToolResult, 0, 10)
	for i := 0; i < 10; i++ {
		items = append(items, pendingToolResult{
			Tag:      deferredResultHeader,
			ToolName: "tool" + itoaMaisaka(i),
			Content:  strings.Repeat("y", maxDeferredItemRunes),
		})
	}
	out := formatPendingResults(items)
	if len([]rune(out)) > maxDeferredResultRunes {
		t.Fatalf("总长应受上限约束，实际 %d", len([]rune(out)))
	}
	if !strings.Contains(out, "已省略") {
		t.Fatalf("超限应注明省略数量，实际 %q", out)
	}
	// 最新的应保留，最早的应被省掉。
	if !strings.Contains(out, "tool9") {
		t.Fatalf("最新条目应保留，实际 %q", out)
	}
	if strings.Contains(out, "tool0:") {
		t.Fatalf("最旧条目应被省略，实际 %q", out)
	}
}

// TestFormatPendingResultsEmpty 验证空队列返回空串。
func TestFormatPendingResultsEmpty(t *testing.T) {
	if got := formatPendingResults(nil); got != "" {
		t.Fatalf("空列表应返回空串，实际 %q", got)
	}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	if got := rt.drainPendingToolResults(); got != "" {
		t.Fatalf("空队列 drain 应返回空串，实际 %q", got)
	}
}

// TestQueueToolResultEmptyContent 验证空结果用占位符而不是空条目。
func TestQueueToolResultEmptyContent(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.appendToolResultToHistory("noop", "   ")
	out := rt.drainPendingToolResults()
	if !strings.Contains(out, "(无输出)") {
		t.Fatalf("空结果应显示占位符，实际 %q", out)
	}
}

// TestDeferredResultsSurviveAcrossCycles 验证第二次 drain 只取走新结果。
func TestDeferredResultsSurviveAcrossCycles(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.appendToolResultToHistory("t1", "第一轮结果")
	first := rt.drainPendingToolResults()
	rt.appendToolResultToHistory("t2", "第二轮结果")
	second := rt.drainPendingToolResults()

	if !strings.Contains(first, "第一轮结果") {
		t.Fatalf("首轮应含第一轮结果，实际 %q", first)
	}
	if strings.Contains(second, "第一轮结果") {
		t.Fatalf("第二轮不应重复第一轮结果，实际 %q", second)
	}
	if !strings.Contains(second, "第二轮结果") {
		t.Fatalf("第二轮应含第二轮结果，实际 %q", second)
	}
}
