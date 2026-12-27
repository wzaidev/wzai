package maisaka

// 本文件实现工具调用的重复循环守卫（对应 Hermes tools/tool_guardrails.py 中
// “同一工具 + 同一参数反复调用”的判定）。
//
// 为什么需要：模型在工具失败或结果不符合预期时，会原封不动地再调一次。
// 这类调用不会产生任何新信息，只会烧钱并拖长回合；把原因回传给模型
// 比直接中断更有效——它通常能自己换参数或换做法。

import (
	"encoding/json"
	"fmt"
)

const (
	// defaultToolRepeatThreshold 是允许的连续相同调用次数（含第一次）。
	defaultToolRepeatThreshold = 3
	// defaultToolRepeatAbort 是达到该次数后直接终止回合。
	defaultToolRepeatAbort = 5
)

// ToolLoopGuard 检测“同一工具 + 同一参数”的连续重复调用。
//
// 只比较连续调用：模型换成别的工具再换回来时计数会重置，
// 这是有意为之（先查资料再重试同一操作是正常行为）。
type ToolLoopGuard struct {
	threshold int
	abortAt   int
	lastSig   string
	repeats   int
}

// NewToolLoopGuard 创建守卫；threshold<=0 时使用默认值。
func NewToolLoopGuard(threshold int) *ToolLoopGuard {
	if threshold <= 0 {
		threshold = defaultToolRepeatThreshold
	}
	return &ToolLoopGuard{threshold: threshold, abortAt: defaultToolRepeatAbort}
}

// Observe 记录一次工具调用，返回 (是否允许执行, 回传给模型的提示, 是否应终止回合)。
//
// 参数序列化用 encoding/json，map key 会自动排序，因此同样的参数
// 无论构造顺序如何都会得到同一个签名。
func (g *ToolLoopGuard) Observe(name string, args map[string]any) (allow bool, notice string, abort bool) {
	sig := name + "\x00" + mustJSON(args)
	if sig == g.lastSig {
		g.repeats++
	} else {
		g.lastSig = sig
		g.repeats = 1
	}
	if g.repeats < g.threshold {
		return true, "", false
	}
	if g.repeats >= g.abortAt {
		return false, fmt.Sprintf(
			"工具 %s 已连续 %d 次以相同参数调用，判定为无效循环，本回合结束。", name, g.repeats), true
	}
	return false, fmt.Sprintf(
		"工具 %s 已连续 %d 次以相同参数调用，结果不会改变。请换参数、换工具，或直接向用户说明当前结论。",
		name, g.repeats), false
}

// Repeats 返回当前连续重复次数（诊断用）。
func (g *ToolLoopGuard) Repeats() int { return g.repeats }

// mustJSON 序列化参数；失败时退化为空串（此时只按工具名判重）。
func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}
