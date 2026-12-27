package maisaka

// 本文件钉住「回合级打断的第四个消费点：回合收尾清位」。
//
// 背景：`.stop` 置位的是**会话级全局中断位**，三个消费点（工具执行前 /
// 进入 planner 前 / 发送前）都只查不写。此前没有任何生产代码在回合结束时清位，
// 结果是：用户只要发过一次 `.stop`，该会话之后每条消息都会在安全点②直接
// `return nil` —— 不调模型、不回复、也不报错，会话永久沉默。
// Hermes 在 turn_finalizer.py 收尾时调用 agent.clear_interrupt()，这里对齐。
//
// 两条用例分别覆盖：
//   1. 回合开始前已置位 ⇒ 该回合被拦下，**回合结束后清位** ⇒ 下一条消息正常回复；
//   2. 模型调用中途被打断（闸门③）⇒ 回合结束后清位 ⇒ 下一条消息正常回复；
//   3. 清位不得在全局中断登记表里为「从没打断过的会话」创建条目（防泄漏）。

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// pendingWithID 构造一条带指定消息 ID 的待处理消息（去重键按来源消息区分）。
func pendingWithID(sessionID, messageID, text string) []*datamodel.SessionMessage {
	msgs := runCyclePendingMessage(text)
	msgs[0].SessionID = sessionID
	msgs[0].MessageID = messageID
	return msgs
}

// TestRunCycleClearsInterruptAtTurnEnd 验证：
// 已置位打断 ⇒ 本回合被安全点②拦下（不调模型/不发送）⇒ 回合收尾清位 ⇒
// 下一条消息**正常**发起模型调用并发出回复（会话没有被永久噤声）。
func TestRunCycleClearsInterruptAtTurnEnd(t *testing.T) {
	h := newRunCycleHarness(t, []string{runCycleTextResponse("恢复后的正常回复")})
	t.Cleanup(h.rt.ClearInterrupt)
	sessionID := h.rt.opts.SessionID

	h.rt.InterruptTurn("测试打断")
	require.True(t, h.rt.IsInterrupted(), "打断位置位后应为已打断")

	err := h.engine.RunCycle(context.Background(), pendingWithID(sessionID, "in-1", "在吗"))
	require.NoError(t, err)
	assert.Equal(t, int64(0), h.model.calls.Load(), "已打断的回合不应发起模型调用")
	assert.Equal(t, 0, h.sender.count(), "已打断的回合不应发送任何消息")
	assert.False(t, h.rt.IsInterrupted(),
		"回合结束后必须清掉中断位（否则之后每条消息都会被永久拦下）")

	// 下一条消息：中断位已清 ⇒ 正常回复。
	err = h.engine.RunCycle(context.Background(), pendingWithID(sessionID, "in-2", "再来一次"))
	require.NoError(t, err)
	assert.Equal(t, int64(1), h.model.calls.Load(), "清位后下一条消息应正常调用模型")
	assert.Equal(t, 1, h.sender.count(), "清位后下一条消息应正常发出回复（恰好一次）")
}

// TestRunCycleClearsInterruptAfterMidTurnAndNextTurnReplies 验证：
// 模型调用中途被打断（闸门③拦下回复）⇒ 回合收尾同样清位 ⇒
// 下一条消息正常回复；同时钉住「清位不为未登记会话建条目」。
func TestRunCycleClearsInterruptAfterMidTurnAndNextTurnReplies(t *testing.T) {
	sessionID := "session-midturn-cleared"
	var seen atomic.Int64
	h := newMidTurnHarness(t, sessionID, runCycleTextResponse("恢复后的正常回复"), func(rt *Runtime) {
		// 只在第一次模型调用时置位 ⇒ 这是「中途」打断；第二次调用不再打断。
		if seen.Add(1) == 1 {
			rt.InterruptTurn("测试中途打断")
		}
	})

	err := h.engine.RunCycle(context.Background(), midTurnPendingMessage(sessionID, "in-1", "在吗"))
	require.NoError(t, err)
	assert.Equal(t, int64(1), h.model.calls.Load(), "第一次应已发起模型调用（打断发生在中途）")
	assert.Equal(t, 0, h.sender.count(), "中途被打断的回合不得发送回复")
	assert.False(t, h.rt.IsInterrupted(), "中途打断的回合收尾后也必须清位")

	err = h.engine.RunCycle(context.Background(), midTurnPendingMessage(sessionID, "in-2", "再来一次"))
	require.NoError(t, err)
	assert.Equal(t, int64(2), h.model.calls.Load(), "清位后下一回合应再次调用模型")
	assert.Equal(t, 1, h.sender.count(), "清位后下一回合应正常发出回复")

	// 从未置位过打断的会话调用 ClearInterrupt / CurrentInterruptGen 不得创建登记项。
	const fresh = "session-never-interrupted"
	ClearInterrupt(fresh)
	assert.Equal(t, uint64(0), CurrentInterruptGen(fresh))
	interruptRegistry.Lock()
	_, exists := interruptRegistry.entries[fresh]
	interruptRegistry.Unlock()
	assert.False(t, exists, "清位与读取代编号不得为未登记会话创建全局条目")
}
