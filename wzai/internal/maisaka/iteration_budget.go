package maisaka

// 本文件移植 Hermes 的 agent/iteration_budget.py。
//
// 每个 agent（父或子代理）各持一个 IterationBudget：父代理上限是
// MaxInternalRounds，子代理有自己的上限，因此父子总轮数可以超过父上限。
//
// 另外补上 Hermes conversation_loop 的“预算警告比例”与“一次宽限调用”：
//   - 用量达到 warningRatio 时只提醒一次，让模型主动收尾；
//   - 预算耗尽后仍允许一次不带工具的收尾调用（grace call），
//     避免用户什么也收不到。

import (
	"math"
	"sync"
)

// IterationBudget 是线程安全的轮次计数器。
//
// execute_code 这类“程序化工具调用”的轮次可通过 Refund 退还，
// 不计入预算。
type IterationBudget struct {
	mu           sync.Mutex
	maxTotal     int
	used         int
	warningRatio float64
	warned       bool
}

// NewIterationBudget 创建预算。maxTotal<=0 时使用 MaxInternalRounds。
func NewIterationBudget(maxTotal int) *IterationBudget {
	if maxTotal <= 0 {
		maxTotal = MaxInternalRounds
	}
	return &IterationBudget{maxTotal: maxTotal}
}

// SetWarningRatio 设置警告比例（必须严格在 (0,1) 内，否则关闭）。
func (b *IterationBudget) SetWarningRatio(ratio float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio <= 0 || ratio >= 1 {
		b.warningRatio = 0
		return
	}
	b.warningRatio = ratio
}

// Consume 尝试消耗一轮；返回是否允许。
func (b *IterationBudget) Consume() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used >= b.maxTotal {
		return false
	}
	b.used++
	return true
}

// Refund 退还一轮（用于不该计入预算的程序化调用）。
func (b *IterationBudget) Refund() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used > 0 {
		b.used--
	}
}

// Used 返回已用轮数。
func (b *IterationBudget) Used() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Remaining 返回剩余轮数（不为负）。
func (b *IterationBudget) Remaining() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	left := b.maxTotal - b.used
	if left < 0 {
		return 0
	}
	return left
}

// ShouldWarn 在首次达到警告比例时返回 true（只触发一次）。
func (b *IterationBudget) ShouldWarn() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.warningRatio <= 0 || b.warned {
		return false
	}
	if float64(b.used) >= float64(b.maxTotal)*b.warningRatio {
		b.warned = true
		return true
	}
	return false
}

// NormalizeBudgetWarningRatio 把配置值规范化为 (0,1) 内的比例；无效返回 ok=false。
func NormalizeBudgetWarningRatio(value float64) (float64, bool) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 || value >= 1 {
		return 0, false
	}
	return value, true
}

// 预算相关的提示文本。
const (
	// defaultBudgetWarningRatio 是触发“即将用尽”提醒的用量比例。
	defaultBudgetWarningRatio = 0.8
	// BudgetWarningNotice 在接近预算上限时注入，提醒模型收尾。
	BudgetWarningNotice = "[系统提示] 本回合的推理轮次即将用尽。请立刻收敛：直接回复用户你已完成的部分与结论，不要再发起新的工具调用。"
	// BudgetGraceNotice 在预算耗尽后的宽限调用前注入。
	BudgetGraceNotice = "[系统提示] 推理轮次已用尽，这是最后一次机会。不要再调用任何工具，直接用文字回复用户。"
)
