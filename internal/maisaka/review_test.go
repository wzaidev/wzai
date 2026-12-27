package maisaka

// 复盘机制（Hermes /review 对齐）的单元测试。
//
// 契约：
//   - 快照只取 user/assistant 文本，由旧到新，单条按上限截断；
//   - 复盘任务包含“去查证”的明确要求（不能只看摘录就下结论）；
//   - 没有可复盘内容时明确报错，而不是静默返回空。

import (
	"context"
	"strings"
	"testing"
	"time"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
	"github.com/maibot/maibot/internal/visibility"
)

// buildHistory 构造若干条用户/助手消息。
func buildReviewHistory(n int) []maisakaCtx.Message {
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

// TestSnapshotRecentMessagesKeepsOrder 验证快照顺序（由旧到新）。
func TestSnapshotRecentMessagesKeepsOrder(t *testing.T) {
	snap := SnapshotRecentMessages(buildReviewHistory(5), 3)
	if len(snap) != 3 {
		t.Fatalf("应取 3 条，实际 %d", len(snap))
	}
	if snap[0].Text != "消息 2" || snap[2].Text != "消息 4" {
		t.Fatalf("顺序不对: %#v", snap)
	}
}

// TestSnapshotExcludesSystemMessages 验证排除 system 消息。
func TestSnapshotExcludesSystemMessages(t *testing.T) {
	history := []maisakaCtx.Message{
		// deferredSystemMessage 是真正的 system 角色消息（内部工具结果块）。
		&deferredSystemMessage{ContentMessage: maisakaCtx.ContentMessage{
			VisibleText: "系统提示", TS: time.Unix(1, 0),
		}},
		&maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{VisibleText: "用户消息", TS: time.Unix(2, 0)},
		},
	}
	snap := SnapshotRecentMessages(history, 10)
	if len(snap) != 1 {
		t.Fatalf("应只有 1 条，实际 %d", len(snap))
	}
	if snap[0].Text != "用户消息" {
		t.Fatalf("内容不对: %q", snap[0].Text)
	}
}

// TestSnapshotTruncatesLongMessages 验证超长消息被截断。
func TestSnapshotTruncatesLongMessages(t *testing.T) {
	long := strings.Repeat("长", reviewMessageCharCap+100)
	history := []maisakaCtx.Message{
		&maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{VisibleText: long, TS: time.Unix(1, 0)},
		},
	}
	snap := SnapshotRecentMessages(history, 10)
	if len(snap) != 1 {
		t.Fatalf("应取到 1 条，实际 %d", len(snap))
	}
	if len([]rune(snap[0].Text)) > reviewMessageCharCap+20 {
		t.Fatalf("未截断: %d 字符", len([]rune(snap[0].Text)))
	}
	if !strings.Contains(snap[0].Text, "已截断") {
		t.Fatal("截断应有标记")
	}
}

// TestBuildReviewTaskDemandsVerification 验证任务要求实际查证。
//
// 这是与 Hermes 的关键一致点：审查者不能只看摘录就下结论。
func TestBuildReviewTaskDemandsVerification(t *testing.T) {
	snap := []ReviewMessage{
		{Role: "user", Text: "帮我改一下这个函数"},
		{Role: "assistant", Text: "改好了，这里是 diff"},
	}
	goal, brief := BuildReviewTask(snap, "重点看边界条件", visibility.Audience{})

	if !strings.Contains(goal, "重点看边界条件") {
		t.Fatalf("goal 应包含重点: %q", goal)
	}
	if !strings.Contains(brief, "查证") {
		t.Fatalf("brief 应要求查证: %q", brief)
	}
	if !strings.Contains(brief, "区分") {
		t.Fatalf("brief 应要求区分验证与阅读: %q", brief)
	}
	if !strings.Contains(brief, "帮我改一下这个函数") {
		t.Fatalf("brief 应包含摘录: %q", brief)
	}
	if !strings.Contains(brief, "重点看边界条件") {
		t.Fatalf("brief 应包含用户重点: %q", brief)
	}
}

// TestBuildReviewTaskGoalTruncated 验证 goal 长度受限。
func TestBuildReviewTaskGoalTruncated(t *testing.T) {
	goal, _ := BuildReviewTask(nil, strings.Repeat("重点", 100), visibility.Audience{})
	if len([]rune(goal)) > 81 {
		t.Fatalf("goal 应被截断: %d 字符", len([]rune(goal)))
	}
}

// TestFormatReviewDispatchNote 验证派发提示。
func TestFormatReviewDispatchNote(t *testing.T) {
	if note := FormatReviewDispatchNote(true, ""); !strings.Contains(note, "复盘已开始") {
		t.Fatalf("派发提示不对: %q", note)
	}
	if note := FormatReviewDispatchNote(false, "结论内容"); !strings.Contains(note, "结论内容") {
		t.Fatalf("同步提示应含结论: %q", note)
	}
}

// fakeReviewRunner 是 ReviewRunner 的测试实现。
type fakeReviewRunner struct {
	goal       string
	brief      string
	conclusion string
	dispatched bool
	err        error
	called     int
}

func (f *fakeReviewRunner) RunReview(_ context.Context, goal, brief string) (string, bool, error) {
	f.called++
	f.goal = goal
	f.brief = brief
	return f.conclusion, f.dispatched, f.err
}

// TestStartReviewDispatches 验证复盘派发流程。
func TestStartReviewDispatches(t *testing.T) {
	runner := &fakeReviewRunner{conclusion: "复盘结论", dispatched: false}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1", IsGroupChat: false})
	rt.chatHistory = buildReviewHistory(3)
	rt.SetReviewRunner(runner)

	result, err := rt.StartReview(context.Background(), "看看有没有问题")
	if err != nil {
		t.Fatalf("复盘失败: %v", err)
	}
	if runner.called != 1 {
		t.Fatalf("应调用一次执行器，实际 %d", runner.called)
	}
	if !strings.Contains(runner.goal, "看看有没有问题") {
		t.Fatalf("goal 不对: %q", runner.goal)
	}
	if !strings.Contains(runner.brief, "消息 0") {
		t.Fatalf("brief 应含对话摘录: %q", runner.brief)
	}
	if !strings.Contains(result.Note, "复盘结论") {
		t.Fatalf("提示应含结论: %q", result.Note)
	}
}

// TestStartReviewEmptyHistory 验证空历史报错。
func TestStartReviewEmptyHistory(t *testing.T) {
	runner := &fakeReviewRunner{conclusion: "x"}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.SetReviewRunner(runner)

	if _, err := rt.StartReview(context.Background(), ""); err == nil {
		t.Fatal("没有内容时复盘应报错")
	}
	if runner.called != 0 {
		t.Fatal("没有内容时不应调用执行器")
	}
}

// TestStartReviewNoRunner 验证未注入执行器时报错。
func TestStartReviewNoRunner(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.chatHistory = buildReviewHistory(3)
	if _, err := rt.StartReview(context.Background(), ""); err == nil {
		t.Fatal("未启用复盘时应报错")
	}
}
