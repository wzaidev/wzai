package human

// `.stop` / `.中断` 命令的回归测试。
//
// 之前这个命令没有任何测试。除了「有回合时置位中断位」，还要钉住空闲态：
// 空闲时没有「当前回合」可停，**不得**置位中断位 —— 否则下一条普通消息会在
// 推理引擎的安全点②被这个陈旧中断位直接吞掉（不调模型、不回复、不报错）。

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestStopWhenIdleDoesNotSetInterrupt 验证空闲时执行 `.stop`（含别名）只提示、
// 不置位中断位，因此不会污染该会话的下一条普通消息。
func TestStopWhenIdleDoesNotSetInterrupt(t *testing.T) {
	h := newHarness(t)
	agent := h.agent(t)

	for _, cmd := range []string{".stop", ".中断"} {
		e := event(memberUser, "private", "", cmd)
		reply := h.send(t, e)
		assert.Contains(t, reply, "当前没有进行中的回合", "%s 在空闲时应明确提示没有回合可打断", cmd)
		session := sessionIDOfEvent(e)
		assert.False(t, agent.IsInterrupted(session), "%s 空闲时不得置位中断位", cmd)
		assert.False(t, agent.IsTurnActive(session), "刚发完命令不应误报有进行中回合")
	}
}
