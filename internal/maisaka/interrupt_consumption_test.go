package maisaka

// 本文件钉住「回合级打断的**第一个消费点**：执行工具之前」。
//
// 背景：maisaka-core 已落地中断位的三件套（置位 ✓ / 查询 ✓ / 清除 ✓）✓ ——
// 但**没有消费点**就等于「实现了但没人用」✗（本会话一直在治这个病 ✓）。
//
// ⇒ 消费点一共四处 ✓（Hermes `interrupt.py` 的口径 ✓）：
// ①**执行工具之前** ✓（**本文件** ✓）—— 已被打断 ⇒ **不再执行任何工具** ✓；
// ②planner 循环顶部 ✓（回合开始时查 ✓）；
// ③**发送前最后一道闸** ✓（最重要 ✓ —— 阻止那条已经被打掉的回复发出去 ✓）；
// ④回合结束清位 ✓。
//
// ⚠️ **本文件只钉 ①** ✓ —— ②③④ 落在 `reasoning_engine.go` ✓
// ⇒ 那个文件**正排着队**（vis-notes 的去重键 ✓ → plugin-suite 的 M8 ✓ → 我接 ②③④ ✓）✓
// ⇒ ⇒ **一次只做一处** ✓ ⇒ **别把三处一起改** ✗（会互相覆盖 ✗）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestInterruptedTurnDoesNotRunTools 验证：
// 已打断 ⇒ 工具**不执行** ✓（结果里明确说「已打断」✓）✓。
func TestInterruptedTurnDoesNotRunTools(t *testing.T) {
	const session = "session-interrupt-consume"
	rt := NewRuntime(RuntimeOptions{SessionID: session})
	ClearInterrupt(session)
	t.Cleanup(func() { ClearInterrupt(session) })

	// 未打断 ⇒ 正常走工具分发（这里用一个不存在的工具名当「可观察的行为」✓）。
	before := rt.runBuiltinTool(context.Background(), "no_such_tool_xyz", nil)
	assert.NotContains(t, before, "已打断", "未打断时不该被拦")

	// 打断 ⇒ 工具不再执行 ✓。
	InterruptTurn(session, "用户按了停止")
	out := rt.runBuiltinTool(context.Background(), "no_such_tool_xyz", nil)
	assert.Contains(t, out, "已打断", "已打断时必须拦下工具执行")
	assert.Contains(t, out, "用户按了停止", "结果里要带上中断原因（模型才知道发生了什么）")
	assert.NotContains(t, out, "no_such_tool_xyz 不存在",
		"拦下之后**不该**再走到工具分发（那说明闸门装晚了）")
}

// TestInterruptIsNotClearedByToolExecution 验证：
// **执行工具不会清掉中断位** ✓ —— 否则第一个工具就把标记清了 ⇒ 后面全都继续跑 ✗✗。
func TestInterruptIsNotClearedByToolExecution(t *testing.T) {
	const session = "session-interrupt-persist"
	rt := NewRuntime(RuntimeOptions{SessionID: session})
	ClearInterrupt(session)
	t.Cleanup(func() { ClearInterrupt(session) })

	InterruptTurn(session, "停下")
	_ = rt.runBuiltinTool(context.Background(), "no_such_tool_xyz", nil)

	assert.True(t, IsInterrupted(session),
		"执行工具**绝不能**清掉中断位（清位是回合收尾的职责）")
}
