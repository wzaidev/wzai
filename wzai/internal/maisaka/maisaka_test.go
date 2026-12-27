package maisaka

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 测试工具结果暂存。对应 Python 的 tool_result_store。

func TestToolResultStore_SaveAndGet(t *testing.T) {
	s := NewToolResultStore()
	id1 := s.Save("s1", "query_memory", "content1")
	id2 := s.Save("s1", "query_memory", "content2")
	if id1 != "r1" || id2 != "r2" {
		t.Fatalf("编号应为 r1, r2，实际 %s, %s", id1, id2)
	}
	r, ok := s.Get("s1", "r1")
	if !ok || r.Content != "content1" {
		t.Fatalf("应取回 r1 content1，实际 ok=%v content=%s", ok, r.Content)
	}
	if _, ok := s.Get("s1", "r999"); ok {
		t.Fatal("不存在的编号应返回 false")
	}
}

func TestToolResultStore_PerSessionIsolation(t *testing.T) {
	s := NewToolResultStore()
	id1 := s.Save("s1", "tool", "content_s1")
	id2 := s.Save("s2", "tool", "content_s2")
	if id1 != "r1" || id2 != "r1" {
		t.Fatalf("不同会话应独立编号，实际 %s %s", id1, id2)
	}
	// s1 的 r1 内容应为 content_s1
	r1, ok := s.Get("s1", id1)
	if !ok || r1.Content != "content_s1" {
		t.Fatalf("s1 的 r1 应为 content_s1，实际 ok=%v content=%s", ok, r1.Content)
	}
	// s2 的 r1 内容应为 content_s2（独立）
	r2, ok := s.Get("s2", id2)
	if !ok || r2.Content != "content_s2" {
		t.Fatalf("s2 的 r1 应为 content_s2，实际 ok=%v content=%s", ok, r2.Content)
	}
}

func TestToolResultStore_Eviction(t *testing.T) {
	s := NewToolResultStore()
	for i := 0; i < MaxStoredResultsPerSession+5; i++ {
		s.Save("s1", "tool", "content")
	}
	// 超出上限后最早的应被淘汰
	if _, ok := s.Get("s1", "r1"); ok {
		t.Fatal("最早的应已被淘汰")
	}
	// 最近的应存在
	count := 0
	for i := MaxStoredResultsPerSession; i < MaxStoredResultsPerSession+5; i++ {
		if _, ok := s.Get("s1", "r"+itoaMaisaka(i)); ok {
			count++
		}
	}
	if count < 5 {
		t.Fatalf("最近的应存在，实际 %d", count)
	}
}

// 测试工具结果整理判定。
func TestShouldCondenseToolResult(t *testing.T) {
	if ShouldCondenseToolResult("query_memory", "short", true, false, 4000) {
		t.Fatal("短结果不应整理")
	}
	if ShouldCondenseToolResult("query_memory", strings.Repeat("x", 5000), true, false, 4000) {
		// 应整理
	}
	if !ShouldCondenseToolResult("query_memory", strings.Repeat("x", 5000), true, false, 4000) {
		t.Fatal("长成功结果应整理")
	}
	if ShouldCondenseToolResult("query_memory", strings.Repeat("x", 5000), false, false, 4000) {
		t.Fatal("失败结果不应整理")
	}
	if ShouldCondenseToolResult("reply", strings.Repeat("x", 5000), true, false, 4000) {
		t.Fatal("排除列表中的工具不应整理")
	}
	if ShouldCondenseToolResult("query_memory", strings.Repeat("x", 5000), true, true, 4000) {
		t.Fatal("已预览的结果不应整理")
	}
}

func TestBuildToolResultCondenseTask(t *testing.T) {
	call := ToolCallSnapshot{CallID: "c1", FuncName: "query_memory", Args: map[string]any{"query": "天气"}}
	task := BuildToolResultCondenseTask(call, strings.Repeat("x", 100), "想查天气")
	if task == "" {
		t.Fatal("应返回非空任务文本")
	}
}

// 测试模式策略。
func TestIsIdleCycleReason(t *testing.T) {
	if !IsIdleCycleReason("planner_no_tool_end") {
		t.Fatal("planner_no_tool_end 应为空闲原因")
	}
	if !IsIdleCycleReason("tool_pause:wait") {
		t.Fatal("tool_pause:wait 应为空闲原因")
	}
	if IsIdleCycleReason("reply") {
		t.Fatal("reply 不应为空闲原因")
	}
}

func TestBuildConsecutiveWaitReminders(t *testing.T) {
	if r := BuildConsecutiveWaitReminders(2, "reminder"); len(r) != 0 {
		t.Fatal("count<3 不应提醒")
	}
	if r := BuildConsecutiveWaitReminders(3, "reminder"); len(r) != 1 {
		t.Fatal("count>=3 应提醒一次")
	}
	if r := BuildConsecutiveWaitReminders(3, "  "); len(r) != 0 {
		t.Fatal("空提示不应提醒")
	}
}

func TestAttentionDriftPromptBlock(t *testing.T) {
	group := true
	cfg := AttentionDriftConfig{Enabled: true, DriftLevel: DriftActive, AnchorPolicy: AnchorBalanced, ReactionStyle: ReactionNatural}
	out := BuildAttentionDriftPromptBlock(&group, cfg, "zh-CN")
	if out == "" {
		t.Fatal("启用时应返回非空")
	}
	disabled := AttentionDriftConfig{Enabled: false}
	if out := BuildAttentionDriftPromptBlock(&group, disabled, "zh-CN"); out != "" {
		t.Fatal("未启用应返回空")
	}
	if out := BuildAttentionDriftPromptBlock(nil, cfg, "zh-CN"); out != "" {
		t.Fatal("未知聊天类型应返回空")
	}
}

func TestJargonMatch(t *testing.T) {
	texts := []string{"今天天气真不错", "这个yyds", "yyds好吧"}
	candidates := []JargonCandidate{
		{Content: "yyds", Meaning: "永远的神", Count: 5},
		{Content: "天气", Meaning: "气象", Count: 2},
	}
	highFreq := map[string]HighFrequencyTermSummary{
		"yyds": {Term: "yyds", Rank: 1, OccurrenceCount: 10},
	}
	matches := MatchJargonsForContext(texts, candidates, highFreq, 10)
	if len(matches) == 0 {
		t.Fatal("应命中至少一条")
	}
	// yyds 有高频词加权，应排第一
	if matches[0].Content != "yyds" {
		t.Fatalf("yyds 应排第一（高频词加权），实际 %s", matches[0].Content)
	}
}

func TestNormalizeMatchText(t *testing.T) {
	if got := NormalizeMatchText("  Hello World "); got != "hello world" {
		t.Fatalf("应规范化为小写压缩空白，实际 %q", got)
	}
}

func TestSubAgentTaskManager(t *testing.T) {
	m := NewSubAgentTaskManager()
	id := m.AllocateTaskID()
	if id != "subagent-1" {
		t.Fatalf("首个 id 应为 subagent-1，实际 %s", id)
	}
	// 启动一个立即完成的任务
	task := m.Start(id, "test", []string{"query_memory"}, func(ctx context.Context, t *SubAgentTask) (SubAgentOutcome, error) {
		return SubAgentOutcome{Conclusion: "done", ToolUsage: map[string]int{"query_memory": 1}}, nil
	}, nil)
	_ = task
	// 等待完成
	for i := 0; i < 100; i++ {
		if t, ok := m.Get(id); ok && t.Status != SubAgentRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t2, ok := m.Get(id)
	if !ok {
		t.Fatal("任务应存在")
	}
	if t2.Status != SubAgentCompleted {
		t.Fatalf("应已完成，实际 %s", t2.Status)
	}
	if t2.Conclusion != "done" {
		t.Fatalf("结论应为 done，实际 %s", t2.Conclusion)
	}
}

func TestFormatToolUsage(t *testing.T) {
	if got := FormatToolUsage(nil); got != "未调用工具" {
		t.Fatalf("空应返回未调用工具，实际 %s", got)
	}
	if got := FormatToolUsage(map[string]int{"query_memory": 2, "reply": 1}); got == "" {
		t.Fatal("非空应返回非空")
	}
}

func itoaMaisaka(i int) string {
	if i == 0 {
		return "0"
	}
	digits := [20]byte{}
	pos := len(digits)
	for i > 0 {
		pos--
		digits[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(digits[pos:])
}
