package maisaka

// 本文件对应 Hermes tests/agent/test_repetition_guard.py、
// test_stream_runaway_repetition.py、test_iteration_budget_warning.py
// 与 test_empty_response_guard.py 的核心用例。

import (
	"strings"
	"sync"
	"testing"

	"github.com/maibot/maibot/internal/llm"
)

// incidentEcho 是 Hermes 事故 #86581 里被模型重复几百遍的原句。
const incidentEcho = "好，你幫我更改成 Google Gemini 4 31B。"

// TestRepetitionIncidentShape 复现事故形态：叙述行 + 原句逐行重复。
func TestRepetitionIncidentShape(t *testing.T) {
	text := strings.Repeat("We need to verify the model setting.\n"+incidentEcho+"\n", 800)
	if !IsRepetitionDominated(text) {
		t.Fatalf("逐行重复 %d 字符应判定为重复主导", len(text))
	}
}

// TestRepetitionWithoutLineBreaks 覆盖无换行的窗口扫描路径。
func TestRepetitionWithoutLineBreaks(t *testing.T) {
	text := strings.Repeat(incidentEcho, 2000)
	if len(text) < minFragmentLength {
		t.Fatalf("用例文本过短: %d", len(text))
	}
	if !IsRepetitionDominated(text) {
		t.Fatal("无换行重复应判定为重复主导")
	}
}

// TestRepetitionMultilinePeriod 验证长多行单元按真实周期计算覆盖度。
func TestRepetitionMultilinePeriod(t *testing.T) {
	var b strings.Builder
	for line := 0; line < 5; line++ {
		for i := 0; i < 151; i++ {
			b.WriteByte(byte('a' + (line*7+i*3)%26))
		}
		b.WriteByte('\n')
	}
	paragraph := b.String()
	for _, repeat := range []int{20, 100, 400} {
		if !IsRepetitionDominated(strings.Repeat(paragraph, repeat)) {
			t.Fatalf("重复 %d 次的多行单元应判定为重复主导", repeat)
		}
	}
}

// TestRepetitionCounterLoop 覆盖“重复之间差一个计数器”的循环（窗口扫描路径）。
func TestRepetitionCounterLoop(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200; i++ {
		b.WriteString("Step ")
		b.WriteString(testItoa(i))
		b.WriteString(": I will now carefully re-check the configuration file for the error again.\n")
	}
	if !IsRepetitionDominated(b.String()) {
		t.Fatal("带计数器的循环应判定为重复主导")
	}
}

// TestRepetitionUniquePrefixSuffix 验证重复段前后有唯一内容时仍能命中。
func TestRepetitionUniquePrefixSuffix(t *testing.T) {
	paragraph := "A deliberately long repeated paragraph has enough distinct text " +
		"to make its period exceed the guard's minimum anchor length.\n" +
		"It also spans multiple lines, matching the real incident shape.\n"
	repeated := strings.Repeat(paragraph, 20)
	text := strings.Repeat("unique introduction ", 20) + repeated + strings.Repeat(" unique ending", 20)
	if len(repeated) <= len(text)/2 {
		t.Fatalf("用例前提不成立: repeated=%d text=%d", len(repeated), len(text))
	}
	if !IsRepetitionDominated(text) {
		t.Fatal("重复段占主导时应命中")
	}
}

// TestRepetitionLongLegitimateText 验证长且唯一的正常文本不会误报。
func TestRepetitionLongLegitimateText(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 1200; i++ {
		b.WriteString("Sentence number ")
		b.WriteString(testItoa(i))
		b.WriteString(" describes a distinct topic with unique words such as quasar-")
		b.WriteString(testItoa(i))
		b.WriteString(" and nebula-")
		b.WriteString(testItoa(i))
		b.WriteString(" to keep every window distinct. ")
	}
	text := b.String()
	if len(text) < minFragmentLength {
		t.Fatalf("用例文本过短: %d", len(text))
	}
	if IsRepetitionDominated(text) {
		t.Fatal("唯一长文本不应判定为重复主导")
	}
}

// TestRepetitionShortFragment 验证短片段永远放行。
func TestRepetitionShortFragment(t *testing.T) {
	if IsRepetitionDominated(strings.Repeat("A. ", 50)) {
		t.Fatal("短片段不应判定")
	}
	if IsRepetitionDominated("hello ") {
		t.Fatal("短文本不应判定")
	}
	if IsRepetitionDominated("") {
		t.Fatal("空串不应判定")
	}
}

// TestRepetitionNotDominant 验证分散的少量重复不会误报。
func TestRepetitionNotDominant(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 3000; i++ {
		b.WriteString("unique filler token ")
		b.WriteString(testItoa(i))
		b.WriteString(" ")
	}
	text := b.String() + strings.Repeat("\n"+incidentEcho+"\n", 30)
	if IsRepetitionDominated(text) {
		t.Fatal("重复未占主导时不应命中")
	}
}

// TestRunawayRequiresDistinctLineShape 验证批量不同行不会被判为失控。
func TestRunawayRequiresDistinctLineShape(t *testing.T) {
	var b strings.Builder
	b.WriteString(strings.Repeat("same repeated line\n", 200))
	runaway := b.String()
	if !IsRunawayRepetition(runaway) {
		t.Fatal("整段同一行应判定为失控")
	}

	var batch strings.Builder
	for i := 0; i < 400; i++ {
		batch.WriteString("INSERT INTO t VALUES (")
		batch.WriteString(testItoa(i))
		batch.WriteString(", 'payload-")
		batch.WriteString(testItoa(i))
		batch.WriteString("');\n")
	}
	if IsRunawayRepetition(batch.String()) {
		t.Fatal("批量不同行不应判定为失控")
	}
}

// TestRunawayStreamWatch 验证流式监视器在达到阈值后才触发。
func TestRunawayStreamWatch(t *testing.T) {
	w := NewRunawayStreamWatch()
	if w.Feed(strings.Repeat(incidentEcho, 10)) {
		t.Fatal("短流不应触发")
	}
	triggered := false
	for i := 0; i < 200; i++ {
		if w.Feed(strings.Repeat(incidentEcho+"\n", 50)) {
			triggered = true
			break
		}
	}
	if !triggered {
		t.Fatal("持续重复的流应触发失控判定")
	}
}

// TestIterationBudgetBasics 覆盖 consume/refund/remaining 与警告比例。
func TestIterationBudgetBasics(t *testing.T) {
	b := NewIterationBudget(4)
	b.SetWarningRatio(0.5)
	for i := 0; i < 2; i++ {
		if !b.Consume() {
			t.Fatalf("第 %d 次消耗应成功", i+1)
		}
	}
	if !b.ShouldWarn() {
		t.Fatal("达到 50% 应触发一次警告")
	}
	if b.ShouldWarn() {
		t.Fatal("警告只应触发一次")
	}
	b.Refund()
	if b.Used() != 1 {
		t.Fatalf("refund 后 used=%d，期望 1", b.Used())
	}
	for b.Consume() {
	}
	if b.Remaining() != 0 {
		t.Fatalf("耗尽后 remaining=%d，期望 0", b.Remaining())
	}
	if b.Consume() {
		t.Fatal("耗尽后不应再允许消耗")
	}
}

// TestIterationBudgetConcurrent 验证并发下不超发（对应 test_iteration_budget_race.py）。
func TestIterationBudgetConcurrent(t *testing.T) {
	const total = 100
	b := NewIterationBudget(total)
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := 0
	for i := 0; i < total*4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.Consume() {
				mu.Lock()
				granted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if granted != total {
		t.Fatalf("并发发放 %d 次，期望 %d", granted, total)
	}
}

// TestNormalizeBudgetWarningRatio 验证比例规范化。
func TestNormalizeBudgetWarningRatio(t *testing.T) {
	if _, ok := NormalizeBudgetWarningRatio(0); ok {
		t.Fatal("0 应无效")
	}
	if _, ok := NormalizeBudgetWarningRatio(1); ok {
		t.Fatal("1 应无效")
	}
	if r, ok := NormalizeBudgetWarningRatio(0.8); !ok || r != 0.8 {
		t.Fatalf("0.8 应有效，得到 %v/%v", r, ok)
	}
}

// TestEmptyGuardDeterministic 验证“两次同签名零输出”判定为确定性空回复。
func TestEmptyGuardDeterministic(t *testing.T) {
	g := NewEmptyGuard(true, 0)
	zero := &llm.Usage{PromptTokens: 1200, CompletionTokens: 0}
	if g.DeterministicEmpty() {
		t.Fatal("单次空回复不应判定")
	}
	g.Record("m", "p", "stop", zero, false)
	if g.DeterministicEmpty() {
		t.Fatal("一次空回复不应判定")
	}
	g.Record("m", "p", "stop", zero, false)
	if !g.DeterministicEmpty() {
		t.Fatal("两次同签名零输出应判定为确定性空回复")
	}

	// 签名不同 → 不判定。
	g2 := NewEmptyGuard(true, 0)
	g2.Record("m", "p", "stop", zero, false)
	g2.Record("m", "p", "length", zero, false)
	if g2.DeterministicEmpty() {
		t.Fatal("签名不同不应判定")
	}

	// 有输出 token → 不判定。
	g3 := NewEmptyGuard(true, 0)
	hasOutput := &llm.Usage{PromptTokens: 1200, CompletionTokens: 5}
	g3.Record("m", "p", "stop", hasOutput, true)
	g3.Record("m", "p", "stop", hasOutput, true)
	if g3.DeterministicEmpty() {
		t.Fatal("有输出 token 不应判定")
	}
}

// TestEmptyGuardDisabled 验证关闭后退化为固定预算且从不判定。
func TestEmptyGuardDisabled(t *testing.T) {
	g := NewEmptyGuard(false, 0)
	zero := &llm.Usage{PromptTokens: 10, CompletionTokens: 0}
	g.Record("m", "p", "stop", zero, false)
	g.Record("m", "p", "stop", zero, false)
	if g.DeterministicEmpty() {
		t.Fatal("关闭后不应判定")
	}
	if got := g.RetryBudget(100); got != DefaultEmptyRetryBudget {
		t.Fatalf("关闭后预算应为 %d，得到 %d", DefaultEmptyRetryBudget, got)
	}
}

// TestEmptyGuardCostBudget 验证高成本时预算降为 1。
func TestEmptyGuardCostBudget(t *testing.T) {
	g := NewEmptyGuard(true, 0.25)
	if got := g.RetryBudget(0.10); got != DefaultEmptyRetryBudget {
		t.Fatalf("低成本预算应为 %d，得到 %d", DefaultEmptyRetryBudget, got)
	}
	if got := g.RetryBudget(0.30); got != ReducedEmptyRetryBudget {
		t.Fatalf("高成本预算应为 %d，得到 %d", ReducedEmptyRetryBudget, got)
	}
}

// TestToolLoopGuard 验证同工具同参数的连续重复拦截与终止。
func TestToolLoopGuard(t *testing.T) {
	g := NewToolLoopGuard(3)
	args := map[string]any{"path": "a.txt", "n": 1}

	if allow, _, _ := g.Observe("read_file", args); !allow {
		t.Fatal("第一次调用应允许")
	}
	if allow, _, _ := g.Observe("read_file", map[string]any{"n": 1, "path": "a.txt"}); !allow {
		t.Fatal("参数顺序不同但内容相同时仍算第二次，应允许")
	}
	allow, notice, abort := g.Observe("read_file", args)
	if allow || abort {
		t.Fatalf("第三次应拦截但不终止（allow=%v abort=%v）", allow, abort)
	}
	if !strings.Contains(notice, "read_file") {
		t.Fatalf("提示应包含工具名: %q", notice)
	}
	allow, _, abort = g.Observe("read_file", args)
	if allow || abort {
		t.Fatal("第四次仍应拦截")
	}
	allow, _, abort = g.Observe("read_file", args)
	if allow || !abort {
		t.Fatal("第五次应终止回合")
	}
}

// TestToolLoopGuardResetsOnChange 验证换工具或换参数会重置计数。
func TestToolLoopGuardResetsOnChange(t *testing.T) {
	g := NewToolLoopGuard(2)
	g.Observe("read_file", map[string]any{"path": "a"})
	g.Observe("read_file", map[string]any{"path": "b"})
	if g.Repeats() != 1 {
		t.Fatalf("参数变化后 repeats=%d，期望 1", g.Repeats())
	}
}

// itoa 是测试用的整数转字符串（避免引入 strconv 依赖干扰可读性）。
func testItoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}
