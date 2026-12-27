package maisaka

// 自动技能整合（自我复盘后触发）的单元测试。
//
// 契约：
//   - 只有**有实际沉淀**时才整合（复盘没产出就不做）；
//   - 间隔闸门避免频繁改写技能库；
//   - 单次合并数量有上限；
//   - 失败只记日志，不影响对话主链路。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeConsolidator 是 SkillConsolidator 的测试实现。
type fakeConsolidator struct {
	mu        sync.Mutex
	calls     int
	dryRun    bool
	maxMerges int
	summary   string
	err       error
}

func (f *fakeConsolidator) ConsolidateSkills(dryRun bool, maxMerges int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.dryRun = dryRun
	f.maxMerges = maxMerges
	return f.summary, f.err
}

func (f *fakeConsolidator) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeConsolidator) lastMax() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxMerges
}

// TestConsolidateOnlyAfterRealDeposit 验证没有沉淀时不做整合。
func TestConsolidateOnlyAfterRealDeposit(t *testing.T) {
	consolidator := &fakeConsolidator{summary: "合并了 1 本"}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.SetSkillConsolidator(consolidator)
	engine := NewReasoningEngine(rt)

	engine.consolidateAfterSelfReview("")
	engine.consolidateAfterSelfReview("   ")
	time.Sleep(150 * time.Millisecond)
	if consolidator.callCount() != 0 {
		t.Fatalf("没有沉淀时不应整合，实际 %d 次", consolidator.callCount())
	}
}

// TestConsolidateRunsAfterDeposit 验证有沉淀时会整合。
func TestConsolidateRunsAfterDeposit(t *testing.T) {
	consolidator := &fakeConsolidator{summary: "合并了 1 本"}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.SetSkillConsolidator(consolidator)
	engine := NewReasoningEngine(rt)

	engine.consolidateAfterSelfReview("更新了部署技能")
	waitFor(t, 2*time.Second, func() bool { return consolidator.callCount() >= 1 })

	if consolidator.lastMax() != maxAutoConsolidateMerges {
		t.Fatalf("单次合并上限应为 %d，实际 %d", maxAutoConsolidateMerges, consolidator.lastMax())
	}
}

// TestConsolidateIntervalGate 验证间隔闸门。
func TestConsolidateIntervalGate(t *testing.T) {
	consolidator := &fakeConsolidator{summary: "合并了 1 本"}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.SetSkillConsolidator(consolidator)
	engine := NewReasoningEngine(rt)

	engine.consolidateAfterSelfReview("沉淀 A")
	waitFor(t, 2*time.Second, func() bool { return consolidator.callCount() >= 1 })

	// 立刻再来一次：被闸门挡住。
	engine.consolidateAfterSelfReview("沉淀 B")
	time.Sleep(150 * time.Millisecond)
	if consolidator.callCount() != 1 {
		t.Fatalf("间隔内不应重复整合，实际 %d 次", consolidator.callCount())
	}

	// 把上次时间往前挪，闸门放行。
	rt.mu.Lock()
	rt.lastConsolidateAt = time.Now().Add(-2 * minConsolidateInterval)
	rt.mu.Unlock()
	engine.consolidateAfterSelfReview("沉淀 C")
	waitFor(t, 2*time.Second, func() bool { return consolidator.callCount() >= 2 })
}

// TestConsolidateNoConsolidator 验证未注入整合器时不报错。
func TestConsolidateNoConsolidator(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	engine := NewReasoningEngine(rt)
	engine.consolidateAfterSelfReview("沉淀") // 不应 panic
}

// TestConsolidateErrorDoesNotPanic 验证整合失败不影响主链路。
func TestConsolidateErrorDoesNotPanic(t *testing.T) {
	consolidator := &fakeConsolidator{err: context.DeadlineExceeded}
	rt := NewRuntime(RuntimeOptions{SessionID: "s1"})
	rt.SetSkillConsolidator(consolidator)
	engine := NewReasoningEngine(rt)

	engine.consolidateAfterSelfReview("沉淀")
	waitFor(t, 2*time.Second, func() bool { return consolidator.callCount() >= 1 })
	// 不应 panic（错误被吞掉，只记日志）。
	if !strings.Contains("ok", "ok") {
		t.Fatal("unreachable")
	}
}
