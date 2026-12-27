package maisaka

// 基于 token 预算的上下文压缩（Hermes context_compressor 对齐）的单元测试。
//
// 覆盖：
//   - token 估算与阈值计算（含小窗口抬价与地板封顶）；
//   - prune 的四个 pass（去重、压缩旧结果、裁剪参数、退休图片）；
//   - 尾部保护；
//   - 窗口规划（头尾保留、中间可压缩、边界对齐）。

import (
	"strings"
	"testing"
	"time"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

// toolMsg 构造一条工具结果消息。
func toolMsg(content, toolName string) maisakaCtx.Message {
	return &maisakaCtx.ToolResultMessage{
		Content:    content,
		TS:         time.Unix(1, 0),
		ToolName:   toolName,
		ToolCallID: "c1",
		Success:    true,
	}
}

// userMsg 构造一条用户消息。
func userMsg(text string) maisakaCtx.Message {
	return &maisakaCtx.SessionBackedMessage{
		ContentMessage: maisakaCtx.ContentMessage{
			VisibleText: text,
			TS:          time.Unix(1, 0),
		},
		Original: &maisakaCtx.SessionMessageRef{MessageID: "m1"},
	}
}

// TestEstimateTextTokens 验证 4 字符/token。
func TestEstimateTextTokens(t *testing.T) {
	if got := EstimateTextTokens(""); got != 0 {
		t.Fatalf("空串应为 0 token，得到 %d", got)
	}
	if got := EstimateTextTokens("100% 完成度"); got == 0 {
		t.Fatal("非空文本应有 token 估算")
	}
	if got := EstimateTextTokens("abcd"); got != 1 {
		t.Fatalf("4 字符应为 1 token，得到 %d", got)
	}
	if got := EstimateTextTokens("abcde"); got != 2 {
		t.Fatalf("5 字符应向上取整为 2 token，得到 %d", got)
	}
}

// TestEstimateMessageTokensIncludesOverhead 验证每条消息有固定开销。
func TestEstimateMessageTokensIncludesOverhead(t *testing.T) {
	msg := toolMsg("abcd", "read_file")
	got := EstimateMessageTokens(msg)
	if got != 1+MessageOverheadTokens {
		t.Fatalf("应含 %d 开销，得到 %d", MessageOverheadTokens, got)
	}
}

// TestEffectiveInputWindow 验证输出预留被扣除。
func TestEffectiveInputWindow(t *testing.T) {
	if got := EffectiveInputWindow(100000, 8000); got != 92000 {
		t.Fatalf("有效窗口应为 92000，得到 %d", got)
	}
	// 预留超过窗口时用整个窗口。
	if got := EffectiveInputWindow(4000, 8000); got != 4000 {
		t.Fatalf("预留超窗口时应为 4000，得到 %d", got)
	}
}

// TestEffectiveThresholdPercentSmallWindow 验证小窗口抬价。
func TestEffectiveThresholdPercentSmallWindow(t *testing.T) {
	// 64K 窗口 → 抬到 75%。
	if got := EffectiveThresholdPercent(64000, 0.5); got != 0.75 {
		t.Fatalf("小窗口应抬到 0.75，得到 %v", got)
	}
	// 大窗口 → 保持 0.5。
	if got := EffectiveThresholdPercent(1000000, 0.5); got != 0.5 {
		t.Fatalf("大窗口应保持 0.5，得到 %v", got)
	}
	// 只抬不降：已经更高时不改。
	if got := EffectiveThresholdPercent(64000, 0.9); got != 0.9 {
		t.Fatalf("不应下调，得到 %v", got)
	}
}

// TestComputeThresholdTokens 验证阈值计算与地板封顶。
func TestComputeThresholdTokens(t *testing.T) {
	// 大窗口：50% 无地板干扰。
	got := ComputeThresholdTokens(1000000, 100000, 0.5)
	if got != 450000 {
		t.Fatalf("大窗口阈值应为 450000，得到 %d", got)
	}

	// 小窗口：地板 64K 生效，但被 85% 预算封顶（否则永远触发不了）。
	got = ComputeThresholdTokens(64000, 0, 0.5)
	if got != 54400 {
		t.Fatalf("小窗口阈值应被 85%% 封顶为 54400，得到 %d", got)
	}
	if got >= 64000 {
		t.Fatalf("阈值不能等于整个窗口（永远触发不了），得到 %d", got)
	}
}

// TestShouldCompactByTokens 验证触发判定。
func TestShouldCompactByTokens(t *testing.T) {
	if ShouldCompactByTokens(100, 0) {
		t.Fatal("阈值为 0 时不应触发")
	}
	if ShouldCompactByTokens(0, 100) {
		t.Fatal("当前为 0 时不应触发")
	}
	if ShouldCompactByTokens(99, 100) {
		t.Fatal("未达阈值不应触发")
	}
	if !ShouldCompactByTokens(100, 100) {
		t.Fatal("达到阈值应触发")
	}
}

// TestPruneDeduplicatesIdenticalToolResults 验证去重（无损）。
func TestPruneDeduplicatesIdenticalToolResults(t *testing.T) {
	same := "完全相同的工具输出内容，重复出现"
	history := []maisakaCtx.Message{
		toolMsg(same, "read_file"),
		toolMsg(same, "read_file"),
		toolMsg(same, "read_file"),
	}
	res := PruneHistory(history, PruneOptions{ProtectTailCount: 0, MinPruneChars: 10})

	if res.DeduplicatedCount != 2 {
		t.Fatalf("应去重 2 条，实际 %d", res.DeduplicatedCount)
	}
	// 最新一份保持完整。
	last := res.Messages[2].(*maisakaCtx.ToolResultMessage)
	if last.Content != same {
		t.Fatalf("最新一份应保持完整: %q", last.Content)
	}
	// 旧的两份变成引用。
	old := res.Messages[0].(*maisakaCtx.ToolResultMessage)
	if !strings.Contains(old.Content, "相同") {
		t.Fatalf("旧份应变成引用: %q", old.Content)
	}
}

// TestPruneCompressesOldToolResults 验证旧结果被压缩、尾部受保护。
func TestPruneCompressesOldToolResults(t *testing.T) {
	long := strings.Repeat("X", 5000)
	tailContent := strings.Repeat("W", 5000)
	history := []maisakaCtx.Message{
		toolMsg(long, "read_file"),
		toolMsg(tailContent, "read_file"), // 尾部，受保护
	}
	res := PruneHistory(history, PruneOptions{ProtectTailCount: 1, MinPruneChars: 200})

	old := res.Messages[0].(*maisakaCtx.ToolResultMessage)
	if len([]rune(old.Content)) >= len([]rune(long)) {
		t.Fatal("旧结果应被压缩")
	}
	if !strings.Contains(old.Content, "输出摘要") {
		t.Fatalf("应标注是摘要: %q", old.Content)
	}
	// 尾部保持原样。
	tail := res.Messages[1].(*maisakaCtx.ToolResultMessage)
	if tail.Content != tailContent {
		t.Fatal("尾部受保护，不应被压缩")
	}
}

// TestPruneDedupeTakesPrecedenceOverSummary 验证去重优先于摘要。
//
// 与 Hermes 的 pass 顺序一致：先去重（无损），再压缩剩下的。
// 完全相同的内容会被替换成引用而不是摘要。
func TestPruneDedupeTakesPrecedenceOverSummary(t *testing.T) {
	same := strings.Repeat("Q", 5000)
	history := []maisakaCtx.Message{
		toolMsg(same, "read_file"),
		toolMsg(same, "read_file"),
	}
	res := PruneHistory(history, PruneOptions{ProtectTailCount: 0, MinPruneChars: 200})
	first := res.Messages[0].(*maisakaCtx.ToolResultMessage)
	if !strings.Contains(first.Content, "相同") {
		t.Fatalf("相同内容应被去重成引用: %q", first.Content)
	}
}

// TestPruneRetiresStaleImages 验证图片负载退休。
func TestPruneRetiresStaleImages(t *testing.T) {
	history := []maisakaCtx.Message{}
	for i := 0; i < 5; i++ {
		history = append(history, toolMsg("[image] data"+testItoa(i), "screenshot"))
	}
	res := PruneHistory(history, PruneOptions{ProtectTailCount: 0, KeepToolImages: 3})
	if res.PrunedCount < 2 {
		t.Fatalf("应退休至少 2 份图片，实际 %d", res.PrunedCount)
	}
	// 最后 3 份保持有图。
	for i := len(history) - 3; i < len(history); i++ {
		if !strings.Contains(res.Messages[i].(*maisakaCtx.ToolResultMessage).Content, "[image]") {
			t.Fatalf("第 %d 份应保留图片", i)
		}
	}
}

// TestPruneReclaimsTokens 验证 token 回收量。
func TestPruneReclaimsTokens(t *testing.T) {
	long := strings.Repeat("Y", 10000)
	history := []maisakaCtx.Message{
		toolMsg(long, "read_file"),
		toolMsg(long, "read_file"),
	}
	res := PruneHistory(history, PruneOptions{ProtectTailCount: 0, MinPruneChars: 200})
	if res.ReclaimedTokens <= 0 {
		t.Fatalf("应回收 token，实际 %d", res.ReclaimedTokens)
	}
}

// TestPruneDoesNotMutateOriginal 验证不修改原切片。
func TestPruneDoesNotMutateOriginal(t *testing.T) {
	long := strings.Repeat("Z", 5000)
	original := toolMsg(long, "read_file")
	history := []maisakaCtx.Message{original}
	PruneHistory(history, PruneOptions{ProtectTailCount: 0, MinPruneChars: 200})
	if original.(*maisakaCtx.ToolResultMessage).Content != long {
		t.Fatal("不得修改原消息")
	}
}

// TestPlanCompactionWindow 验证窗口规划。
func TestPlanCompactionWindow(t *testing.T) {
	history := make([]maisakaCtx.Message, 0, 30)
	for i := 0; i < 30; i++ {
		history = append(history, userMsg("消息 "+testItoa(i)))
	}
	window := PlanCompactionWindow(history, 3, 20)
	if window.CompressStart != 3 {
		t.Fatalf("压缩起点应为 3，得到 %d", window.CompressStart)
	}
	if window.CompressEnd != 10 {
		t.Fatalf("压缩终点应为 10（30-20），得到 %d", window.CompressEnd)
	}
}

// TestPlanCompactionWindowNoRoom 验证头尾交叠时不压缩。
func TestPlanCompactionWindowNoRoom(t *testing.T) {
	history := make([]maisakaCtx.Message, 0, 10)
	for i := 0; i < 10; i++ {
		history = append(history, userMsg("消息 "+testItoa(i)))
	}
	window := PlanCompactionWindow(history, 3, 20)
	if window.CompressEnd > window.CompressStart {
		t.Fatalf("没有可压缩区时应返回空窗口，得到 %+v", window)
	}
}

// TestPlanCompactionWindowAlignsToUserMessage 验证起点向前对齐到用户消息。
func TestPlanCompactionWindowAlignsToUserMessage(t *testing.T) {
	history := []maisakaCtx.Message{
		userMsg("头部 1"),
		userMsg("头部 2"),
		userMsg("头部 3"),
		toolMsg("工具结果", "read_file"), // 起点应跳过它
		userMsg("中间 1"),
		userMsg("中间 2"),
	}
	window := PlanCompactionWindow(history, 3, 1)
	if window.CompressStart != 4 {
		t.Fatalf("起点应对齐到用户消息（4），得到 %d", window.CompressStart)
	}
}

// TestCompressMiddleReplacesRegion 验证中间区被摘要替换。
func TestCompressMiddleReplacesRegion(t *testing.T) {
	history := make([]maisakaCtx.Message, 0, 10)
	for i := 0; i < 10; i++ {
		history = append(history, userMsg("消息 "+testItoa(i)))
	}
	window := PlanCompactionWindow(history, 2, 2)
	out := CompressMiddle(history, window, "摘要内容", maisakaCtx.NewConversationState())

	// 头 2 条 + 1 条摘要 + 尾 2 条。
	if len(out) != 5 {
		t.Fatalf("压缩后应为 5 条，实际 %d", len(out))
	}
	summary, ok := out[2].(*maisakaCtx.ContextSummaryMessage)
	if !ok {
		t.Fatal("第 3 条应是摘要")
	}
	if !strings.Contains(summary.ProcessedPlainText(), "摘要内容") {
		t.Fatalf("摘要内容不对: %q", summary.ProcessedPlainText())
	}
}

// TestCompressMiddleEmptySummaryNoop 验证空摘要不改变历史。
func TestCompressMiddleEmptySummaryNoop(t *testing.T) {
	history := []maisakaCtx.Message{userMsg("a"), userMsg("b"), userMsg("c")}
	out := CompressMiddle(history, CompactionWindow{0, 2}, "  ", maisakaCtx.NewConversationState())
	if len(out) != len(history) {
		t.Fatal("空摘要应保持历史不变")
	}
}
