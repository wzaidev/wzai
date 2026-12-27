package maisaka

// 自我复盘（Hermes background_review 对齐）的单元测试。
//
// 契约：
//   - 复盘材料只含用户/助手的可见文本（不含内部 system 消息）；
//   - 提示词要求“主动沉淀”，并规定读后再写；
//   - 间隔闸门避免每轮都复盘；
//   - 复盘失败不影响主链路。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

// fakeSelfReviewRunner 是 SelfReviewRunner 的测试实现。
type fakeSelfReviewRunner struct {
	mu         sync.Mutex
	calls      int
	transcript string
	summary    string
	err        error
}

func (f *fakeSelfReviewRunner) RunSelfReview(_ context.Context, transcript string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.transcript = transcript
	return f.summary, f.err
}

func (f *fakeSelfReviewRunner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// TestSelfReviewBriefDemandsAction 验证提示词要求主动沉淀。
func TestSelfReviewBriefDemandsAction(t *testing.T) {
	if !strings.Contains(SelfReviewBrief, "主动") {
		t.Fatal("提示词应要求主动沉淀")
	}
	if !strings.Contains(SelfReviewBrief, "读后再写") {
		t.Fatal("提示词应包含读后再写规则")
	}
	if !strings.Contains(SelfReviewBrief, "类级别") {
		t.Fatal("提示词应要求新建类级别技能")
	}
	if !strings.Contains(SelfReviewBrief, "技能信号") {
		t.Fatal("提示词应把用户纠正列为技能信号")
	}
	// 不该诱导沉淀隐私。
	if !strings.Contains(SelfReviewBrief, "隐私") {
		t.Fatal("提示词应禁止沉淀隐私内容")
	}
}

// TestSelfReviewToolsAreWriteOnly 验证复盘者只有写入类工具。
func TestSelfReviewToolsAreWriteOnly(t *testing.T) {
	tools := SelfReviewTools()
	allowed := map[string]bool{
		"skill_list": true, "skill_view": true, "skill_create": true,
		"skill_update": true, "note_add": true, "note_search": true,
		"query_memory": true,
	}
	for _, name := range tools {
		if !allowed[name] {
			t.Fatalf("复盘工具集含非预期工具: %s", name)
		}
	}
	// 不允许复盘者说话或再开子代理。
	for _, forbidden := range []string{"reply", "subagent", "run_command", "wait", "stop"} {
		for _, name := range tools {
			if name == forbidden {
				t.Fatalf("复盘工具集不应包含 %s", forbidden)
			}
		}
	}
}

// TestSelfReviewTranscriptExcludesInternal 验证复盘材料不含内部消息。
func TestSelfReviewTranscriptExcludesInternal(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.chatHistory = []maisakaCtx.Message{
		&deferredSystemMessage{ContentMessage: maisakaCtx.ContentMessage{
			VisibleText: "[上一轮工具结果] 内部内容", TS: time.Unix(1, 0),
		}},
		&maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{VisibleText: "用户说的话", TS: time.Unix(2, 0)},
			Original:       &maisakaCtx.SessionMessageRef{MessageID: "m1"},
		},
	}
	engine := NewReasoningEngine(rt)
	transcript := engine.buildSelfReviewTranscript()

	if strings.Contains(transcript, "内部内容") {
		t.Fatalf("内部消息不应进入复盘材料: %q", transcript)
	}
	if !strings.Contains(transcript, "用户说的话") {
		t.Fatalf("用户消息应进入复盘材料: %q", transcript)
	}
	if !strings.Contains(transcript, "[用户]") {
		t.Fatalf("应带角色标记: %q", transcript)
	}
}

// TestSelfReviewTranscriptEmpty 验证空历史返回空。
func TestSelfReviewTranscriptEmpty(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	engine := NewReasoningEngine(rt)
	if got := engine.buildSelfReviewTranscript(); got != "" {
		t.Fatalf("空历史应返回空，实际 %q", got)
	}
}

// TestSelfReviewIntervalGate 验证间隔闸门。
func TestSelfReviewIntervalGate(t *testing.T) {
	runner := &fakeSelfReviewRunner{summary: "沉淀了 X"}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.chatHistory = []maisakaCtx.Message{
		&maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{VisibleText: "用户说的话", TS: time.Unix(1, 0)},
		},
	}
	rt.SetSelfReviewRunner(runner)
	engine := NewReasoningEngine(rt)

	engine.selfReviewAfterTurn(context.Background())
	waitFor(t, 2*time.Second, func() bool { return runner.callCount() >= 1 })

	// 立刻再触发一次：应被间隔闸门挡住。
	engine.selfReviewAfterTurn(context.Background())
	time.Sleep(200 * time.Millisecond)
	if runner.callCount() != 1 {
		t.Fatalf("间隔内不应重复复盘，实际 %d 次", runner.callCount())
	}

	// 把上次时间往前挪，闸门应放行。
	rt.mu.Lock()
	rt.lastSelfReviewAt = time.Now().Add(-2 * minSelfReviewInterval)
	rt.mu.Unlock()
	engine.selfReviewAfterTurn(context.Background())
	waitFor(t, 2*time.Second, func() bool { return runner.callCount() >= 2 })
}

// TestSelfReviewNoRunner 验证未注入执行器时不报错。
func TestSelfReviewNoRunner(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.chatHistory = []maisakaCtx.Message{
		&maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{VisibleText: "用户说的话", TS: time.Unix(1, 0)},
		},
	}
	engine := NewReasoningEngine(rt)
	engine.selfReviewAfterTurn(context.Background()) // 不应 panic
}

// TestSelfReviewEmptyTranscriptSkipped 验证空材料不触发。
func TestSelfReviewEmptyTranscriptSkipped(t *testing.T) {
	runner := &fakeSelfReviewRunner{summary: "x"}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.SetSelfReviewRunner(runner)
	engine := NewReasoningEngine(rt)

	engine.selfReviewAfterTurn(context.Background())
	time.Sleep(200 * time.Millisecond)
	if runner.callCount() != 0 {
		t.Fatalf("空材料不应触发复盘，实际 %d 次", runner.callCount())
	}
}

// TestFormatSelfReviewSummary 验证摘要渲染。
func TestFormatSelfReviewSummary(t *testing.T) {
	if got := FormatSelfReviewSummary(""); !strings.Contains(got, "没什么可沉淀") {
		t.Fatalf("空摘要渲染不对: %q", got)
	}
	if got := FormatSelfReviewSummary("更新了部署技能"); !strings.Contains(got, "更新了部署技能") {
		t.Fatalf("摘要渲染不对: %q", got)
	}
}

// waitFor 等待条件成立（避免轮询式 sleep）。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待条件超时（%v）", timeout)
}
