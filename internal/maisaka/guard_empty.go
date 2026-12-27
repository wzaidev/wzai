package maisaka

// 本文件移植 Hermes 的 agent/empty_response_guard.py。
//
// 问题：模型偶尔返回“成功但空内容”（零输出 token、通用 finish_reason），
// 常见于被代理层拦下的拒答。默认会白白重试 3 次，每次重新计费整个输入。
//
// 两个互相独立的守卫，都向“保持旧行为”方向失败开放：
//  1. 确定性空回复：连续两次空回复，模型/提供方/finish_reason 相同，
//     且 usage 证明零输出 → 跳过剩余重试，直接交给上层走降级模型。
//  2. 成本感知预算：单次尝试的预估输入成本超过阈值时，把重试预算从 3 降到 1。
//
// 对应关系：
//   - EmptyAttempt / RecordEmptyAttempt ← EmptyAttempt / record_empty_attempt
//   - DeterministicEmpty               ← deterministic_empty
//   - EmptyRetryBudget                 ← empty_retry_budget

import (
	"github.com/maibot/maibot/internal/llm"
)

const (
	// DefaultEmptyRetryBudget 是默认空回复重试次数。
	DefaultEmptyRetryBudget = 3
	// ReducedEmptyRetryBudget 是高成本场景下的重试次数。
	ReducedEmptyRetryBudget = 1
	// DefaultEmptyCostThresholdUSD 是触发降级预算的单次尝试成本（美元）。
	DefaultEmptyCostThresholdUSD = 0.25
	// EmptyResponseNudge 是空回复后注入的催促文本。
	EmptyResponseNudge = "[系统提示] 上一次生成没有返回任何内容。请直接给出对用户可见的文字回复；如果确实无法回答，请说明原因。"
)

// EmptyAttempt 是当前空回复连续段里的一次观测。
type EmptyAttempt struct {
	Model              string
	Provider           string
	FinishReason       string
	UsagePresent       bool
	ZeroOutput         bool
	ObservedGeneration bool
}

// signature 返回“同源”判定用的三元组。
func (a EmptyAttempt) signature() [3]string {
	return [3]string{a.Model, a.Provider, a.FinishReason}
}

// EmptyGuard 跟踪一次回合内的连续空回复。
//
// 每次回合开始调用 Reset；工具成功/压缩/切换降级模型后也应 Reset，
// 因为这些事件会打断“确定性空回复”的前提。
type EmptyGuard struct {
	enabled       bool
	costThreshold float64
	attempts      []EmptyAttempt
	streakCost    float64
}

// NewEmptyGuard 创建守卫。enabled=false 时退化为固定 3 次重试的旧行为。
func NewEmptyGuard(enabled bool, costThresholdUSD float64) *EmptyGuard {
	if costThresholdUSD <= 0 {
		costThresholdUSD = DefaultEmptyCostThresholdUSD
	}
	return &EmptyGuard{enabled: enabled, costThreshold: costThresholdUSD}
}

// Reset 清空当前连续段（新回合、工具成功、压缩、降级后调用）。
func (g *EmptyGuard) Reset() {
	g.attempts = g.attempts[:0]
	g.streakCost = 0
}

// Record 记录一次空回复。
//
// usage 为 nil 表示提供方没有返回用量；此时只有“确实没生成任何内容”才算证据。
// observedGeneration 表示本次响应里是否出现了内容或推理文本。
func (g *EmptyGuard) Record(model, provider, finishReason string, usage *llm.Usage, observedGeneration bool) {
	usagePresent, zeroOutput := false, false
	if usage != nil && usage.PromptTokens > 0 {
		usagePresent = true
		zeroOutput = usage.CompletionTokens == 0
	}
	g.attempts = append(g.attempts, EmptyAttempt{
		Model:              model,
		Provider:           provider,
		FinishReason:       finishReason,
		UsagePresent:       usagePresent,
		ZeroOutput:         zeroOutput,
		ObservedGeneration: observedGeneration,
	})
}

// AddCost 累加一次尝试的预估成本（美元），用于诊断与预算判断。
func (g *EmptyGuard) AddCost(usd float64) {
	if usd > 0 {
		g.streakCost += usd
	}
}

// StreakCost 返回当前连续段的累计预估成本。
func (g *EmptyGuard) StreakCost() float64 { return g.streakCost }

// DeterministicEmpty 判断当前连续段是否“确定为空”。
//
// 要求至少两次同签名尝试；带 usage 的尝试必须都证明零输出，
// 无 usage 的尝试必须都没有观测到生成内容。证据混合时保持重试。
func (g *EmptyGuard) DeterministicEmpty() bool {
	if !g.enabled || len(g.attempts) < 2 {
		return false
	}
	first := g.attempts[0].signature()
	sameSignature := true
	usageProvesEmpty := true
	responseProvesEmpty := true
	for _, a := range g.attempts {
		if a.signature() != first {
			sameSignature = false
		}
		if !a.UsagePresent || !a.ZeroOutput {
			usageProvesEmpty = false
		}
		if a.UsagePresent || a.ObservedGeneration {
			responseProvesEmpty = false
		}
	}
	return sameSignature && (usageProvesEmpty || responseProvesEmpty)
}

// RetryBudget 返回当前连续段允许的重试次数。
//
// estimatedCostUSD 是本次尝试的预估成本；未知时传 0。
func (g *EmptyGuard) RetryBudget(estimatedCostUSD float64) int {
	if !g.enabled {
		return DefaultEmptyRetryBudget
	}
	if estimatedCostUSD > 0 && estimatedCostUSD >= g.costThreshold {
		return ReducedEmptyRetryBudget
	}
	return DefaultEmptyRetryBudget
}
