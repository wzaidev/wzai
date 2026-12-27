package maisaka

// 本文件对应 Hermes tests/agent/test_conversation_compression*.py 的核心契约：
// 触发阈值、prune 不改原文、边界保留尾部、摘要替换而不是叠加、
// ConversationState 校验失败时整体放弃。

import (
	"strings"
	"testing"
	"time"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

// buildHistory 构造 n 条计入上下文的用户消息。
func buildHistory(n int) []maisakaCtx.Message {
	out := make([]maisakaCtx.Message, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, &maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{
				VisibleText: "消息 " + testItoa(i),
				TS:          time.Unix(int64(i), 0),
			},
			Original: &maisakaCtx.SessionMessageRef{MessageID: "m" + testItoa(i)},
		})
	}
	return out
}

// TestShouldCompactContext 验证触发阈值：50% 且不少于最小条数。
func TestShouldCompactContext(t *testing.T) {
	if ShouldCompactContext(5, 30) {
		t.Fatal("条数不足不应触发")
	}
	if ShouldCompactContext(14, 30) {
		t.Fatal("未达 50% 不应触发")
	}
	if !ShouldCompactContext(15, 30) {
		t.Fatal("达到 50% 应触发")
	}
	if ShouldCompactContext(100, 0) {
		t.Fatal("上限为 0 不应触发")
	}
}

// TestPruneToolResultsKeepsHeadAndTail 验证裁剪保留头尾且不改原对象。
func TestPruneToolResultsKeepsHeadAndTail(t *testing.T) {
	long := strings.Repeat("A", 400) + "MIDDLE" + strings.Repeat("B", 400)
	tr := &maisakaCtx.ToolResultMessage{Content: long, ToolName: "read_file", ToolCallID: "c1"}
	history := []maisakaCtx.Message{tr, &maisakaCtx.SessionBackedMessage{}}

	out := PruneToolResults(history, 1)
	pruned, ok := out[0].(*maisakaCtx.ToolResultMessage)
	if !ok {
		t.Fatal("裁剪后仍应是工具结果消息")
	}
	if len([]rune(pruned.Content)) >= len([]rune(long)) {
		t.Fatalf("裁剪后应变短: %d >= %d", len([]rune(pruned.Content)), len([]rune(long)))
	}
	if !strings.HasPrefix(pruned.Content, strings.Repeat("A", 20)) {
		t.Fatal("应保留头部")
	}
	if !strings.HasSuffix(pruned.Content, strings.Repeat("B", 20)) {
		t.Fatal("应保留尾部")
	}
	if strings.Contains(pruned.Content, "MIDDLE") {
		t.Fatal("中段应被裁掉")
	}
	if tr.Content != long {
		t.Fatal("不得修改原对象")
	}
}

// TestPruneToolResultsSkipsShort 验证短结果不裁剪。
func TestPruneToolResultsSkipsShort(t *testing.T) {
	tr := &maisakaCtx.ToolResultMessage{Content: "short"}
	out := PruneToolResults([]maisakaCtx.Message{tr}, 1)
	if got := out[0].(*maisakaCtx.ToolResultMessage); got.Content != "short" {
		t.Fatalf("短结果不应变化: %q", got.Content)
	}
}

// TestFindCompactionBoundary 验证边界保留尾部约一半消息。
func TestFindCompactionBoundary(t *testing.T) {
	history := buildHistory(40)
	boundary := FindCompactionBoundary(history, 30)
	if boundary <= 0 || boundary >= len(history) {
		t.Fatalf("边界应在 (0,%d) 内，得到 %d", len(history), boundary)
	}
	kept := len(history) - boundary
	if kept < 5 {
		t.Fatalf("至少保留 5 条，实际 %d", kept)
	}
	if kept > 30 {
		t.Fatalf("保留条数不应超过上限，实际 %d", kept)
	}
}

// TestApplyCompactionReplacesSummary 验证旧摘要被替换而不是叠加。
func TestApplyCompactionReplacesSummary(t *testing.T) {
	now := time.Unix(1000, 0)
	history := []maisakaCtx.Message{
		maisakaCtx.NewContextSummaryMessage("旧摘要", now),
	}
	history = append(history, buildHistory(10)...)

	out := ApplyCompaction(history, 5, "新摘要", now)
	if len(out) != 1+(len(history)-5) {
		t.Fatalf("结果长度 %d，期望 %d", len(out), 1+(len(history)-5))
	}
	summary, ok := out[0].(*maisakaCtx.ContextSummaryMessage)
	if !ok {
		t.Fatal("第一条应是状态摘要")
	}
	if !strings.Contains(summary.ProcessedPlainText(), "新摘要") {
		t.Fatalf("摘要内容不对: %q", summary.ProcessedPlainText())
	}
	for _, msg := range out[1:] {
		if _, isSummary := msg.(*maisakaCtx.ContextSummaryMessage); isSummary {
			t.Fatal("不应残留旧摘要")
		}
	}
}

// TestApplyCompactionRejectsEmpty 验证空摘要不改变历史。
func TestApplyCompactionRejectsEmpty(t *testing.T) {
	history := buildHistory(10)
	out := ApplyCompaction(history, 5, "   ", time.Now())
	if len(out) != len(history) {
		t.Fatal("空摘要应保持历史不变")
	}
}

// TestValidateAndCleanSummary 验证严格校验与截断。
func TestValidateAndCleanSummary(t *testing.T) {
	good := `{"topics":["部署"],"background":[],"progress":["已完成复制"],"pending":[],"agreements":[]}`
	rendered, state, err := ValidateAndCleanSummary(good, 0)
	if err != nil {
		t.Fatalf("合法摘要不应报错: %v", err)
	}
	if len(state.Topics) != 1 || state.Topics[0] != "部署" {
		t.Fatalf("topics 解析错误: %#v", state.Topics)
	}
	if !strings.Contains(rendered, "当前话题") {
		t.Fatalf("渲染缺少标签: %q", rendered)
	}

	// 未知字段必须拒绝（对应 pydantic extra=forbid）。
	if _, _, err := ValidateAndCleanSummary(`{"topics":["x"],"bogus":1}`, 0); err == nil {
		t.Fatal("未知字段应被拒绝")
	}
	// 全空必须拒绝。
	if _, _, err := ValidateAndCleanSummary(`{"topics":[],"background":[],"progress":[],"pending":[],"agreements":[]}`, 0); err == nil {
		t.Fatal("空摘要应被拒绝")
	}
	// markdown 围栏应被剥离。
	if _, _, err := ValidateAndCleanSummary("```json\n"+good+"\n```", 0); err != nil {
		t.Fatalf("代码围栏应被剥离: %v", err)
	}
	// 超长应截断。
	long := `{"topics":["` + strings.Repeat("很长的话题", 200) + `"]}`
	rendered, _, err = ValidateAndCleanSummary(long, 100)
	if err != nil {
		t.Fatalf("超长摘要不应报错: %v", err)
	}
	if len([]rune(rendered)) > 120 {
		t.Fatalf("摘要未被截断: %d 字符", len([]rune(rendered)))
	}
	if !strings.Contains(rendered, "摘要已截断") {
		t.Fatal("截断应带标记")
	}
}

// TestBuildCompactionInputSkipsReasoning 验证资料编码不含模型内部推理。
func TestBuildCompactionInputSkipsReasoning(t *testing.T) {
	history := []maisakaCtx.Message{
		&maisakaCtx.ModelOutputMessage{Item: maisakaCtx.Item{Role: maisakaCtx.RoleAssistant, Output: "内部推理"}},
		&maisakaCtx.ToolResultMessage{Content: "工具输出", ToolName: "read_file", ToolCallID: "c1", Success: true},
	}
	input := BuildCompactionInput(history)
	if strings.Contains(input, "内部推理") {
		t.Fatal("不应包含模型内部推理")
	}
	if !strings.Contains(input, "工具输出") {
		t.Fatal("应包含工具结果内容")
	}
}

// TestCompactionPipelineComposition 验证“后处理裁切 → 摘要”组合不会丢结构。
func TestCompactionPipelineComposition(t *testing.T) {
	history := buildHistory(40)
	res := maisakaCtx.ProcessChatHistoryAfterCycle(history, 30, nil, true)
	if len(res.RemovedMessages) == 0 {
		t.Fatal("超过上限后应产生被移除的消息")
	}
	input := BuildCompactionInput(res.RemovedMessages)
	if strings.TrimSpace(input) == "" {
		t.Fatal("被移除的消息应能编码为压缩资料")
	}
	summary := "- 当前话题: 部署\n- 进展与结论: 已完成复制"
	merged := ApplyCompaction(res.History, 0, summary, time.Now())
	if len(merged) != len(res.History) {
		t.Fatal("boundary=0 时不应改动历史")
	}
	merged = append([]maisakaCtx.Message{maisakaCtx.NewContextSummaryMessage(summary, time.Now())}, res.History...)
	if _, ok := merged[0].(*maisakaCtx.ContextSummaryMessage); !ok {
		t.Fatal("摘要应位于历史最前")
	}
}
