package app

// 本文件是**回合级打断**在 app 层的桥接。
//
// 链路：宿主（wzai 插件）→ pkg/agent 门面 → app.System → maisaka 全局会话级
// 中断位表 ⇒ 推理引擎在安全点查询并收尾当前回合 ✓。
//
// ⚠️ 与 `/clear` 的根本区别（模型和用户都会混 ✗）：
//   - InterruptTurn：**只停当前回合**，**会话历史原样保留** ✓；
//   - `/clear`：**连历史一起清掉**（销毁会话运行时）✗。

import (
	"time"

	"github.com/maibot/maibot/internal/maisaka"
)

// InterruptTurn 置位某会话的**回合级中断位**。
//
// 只影响该会话 ⇒ 别的会话照常跑 ✓；**不清历史** ✓。
// reason 是用户可见的中断原因；空串时用内核的默认措辞（不复述用户原文 ✓）。
func (s *System) InterruptTurn(sessionID, reason string) {
	if s == nil {
		return
	}
	maisaka.InterruptTurn(sessionID, reason)
}

// IsInterrupted 返回某会话当前是否处于「已打断」状态。
func (s *System) IsInterrupted(sessionID string) bool {
	if s == nil {
		return false
	}
	return maisaka.IsInterrupted(sessionID)
}

// TurnActive 报告某会话当前是否有进行中（或已排队待处理）的回合。
//
// 宿主侧 `.stop` 用它判断是否真的值得置位中断位：空闲时置位会让
// 下一条普通消息在安全点②被陈旧中断位吞掉。
func (s *System) TurnActive(sessionID string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return false
	}
	value, ok := w.liveRuntimes.Load(sessionID)
	if !ok {
		return false
	}
	rt, ok := value.(*maisaka.Runtime)
	if !ok || rt == nil {
		return false
	}
	return rt.IsTurnActive()
}

// InterruptReason 返回某会话的中断原因（未打断时返回空串）。
func (s *System) InterruptReason(sessionID string) string {
	if s == nil {
		return ""
	}
	return maisaka.InterruptReason(sessionID)
}

// InterruptAt 返回某会话的中断发生时间（未打断时返回零值）。
func (s *System) InterruptAt(sessionID string) time.Time {
	if s == nil {
		return time.Time{}
	}
	return maisaka.InterruptAt(sessionID)
}

// ClearInterrupt 清除某会话的中断位（**不影响聊天历史** ✓）。
func (s *System) ClearInterrupt(sessionID string) {
	if s == nil {
		return
	}
	maisaka.ClearInterrupt(sessionID)
}

// SessionHistoryLength 返回某会话当前的上下文历史条数。
//
// 会话尚无运行时实例时返回 0 ⇒ 「运行时被销毁（/clear）」与「历史被清空」
// 这两种情况都能被区分开 ✓。
func (s *System) SessionHistoryLength(sessionID string) int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return 0
	}
	value, ok := w.liveRuntimes.Load(sessionID)
	if !ok {
		return 0
	}
	rt, ok := value.(*maisaka.Runtime)
	if !ok || rt == nil {
		return 0
	}
	return rt.HistoryLength()
}
