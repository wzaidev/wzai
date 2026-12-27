package agent

// 本文件是**回合级打断**的宿主侧门面。
//
// 宿主（如 wzai 的 human 插件）拿到的是「会话 ID」，不一定持有该会话的
// Maisaka Runtime 实例 ⇒ 这里按会话 ID 转发到内核的全局会话级中断位表 ✓。
//
// ⚠️ 与 `/clear` 的根本区别（模型和用户都会混 ✗）：
//   - `.stop` / InterruptTurn：**只停当前回合**，**会话历史原样保留** ✓；
//   - `.clear` / `/clear`：**连历史一起清掉**（销毁会话运行时）✗。

import (
	"strings"
	"time"
)

// InterruptTurn 置位某会话的**回合级中断位**。
//
// 语义：
//   - 只影响该会话 ⇒ 别的会话照常跑 ✓；
//   - **不清历史** —— 会话上下文原样保留 ✓；
//   - reason 是**用户可见**的中断原因；空串时用内核的默认措辞
//     （不复述用户原文 ⇒ 不把敏感内容带进日志/审计 ✓）。
//
// 返回 true 表示置位成功；sessionID 为空时返回 false。
func (r *Runtime) InterruptTurn(sessionID, reason string) bool {
	if !r.alive() {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	r.sys.InterruptTurn(sessionID, reason)
	return true
}

// IsTurnActive 报告某会话当前是否有进行中（或已排队待处理）的回合。
//
// 宿主用它在 `.stop` 前判断是否真的有回合可以打断：空闲时置位中断位
// 会吞掉下一条普通消息。
func (r *Runtime) IsTurnActive(sessionID string) bool {
	if !r.alive() {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	return r.sys.TurnActive(sessionID)
}

// IsInterrupted 返回某会话当前是否处于「已打断」状态。
//
// 推理引擎在关键路径上查询它：已打断 ⇒ 停止继续跑这一回合 ✓。
func (r *Runtime) IsInterrupted(sessionID string) bool {
	if !r.alive() {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	return r.sys.IsInterrupted(sessionID)
}

// InterruptReason 返回某会话的中断原因（未打断时返回空串）。
func (r *Runtime) InterruptReason(sessionID string) string {
	if !r.alive() {
		return ""
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	return r.sys.InterruptReason(sessionID)
}

// InterruptAt 返回某会话的中断发生时间（未打断时返回零值）。
func (r *Runtime) InterruptAt(sessionID string) time.Time {
	if !r.alive() {
		return time.Time{}
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return time.Time{}
	}
	return r.sys.InterruptAt(sessionID)
}

// ClearInterrupt 清除某会话的中断位。
//
// 注意：**清位不影响聊天历史** ✓ —— 打断位与上下文是两回事。
func (r *Runtime) ClearInterrupt(sessionID string) {
	if !r.alive() {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	r.sys.ClearInterrupt(sessionID)
}

// SessionHistoryLength 返回某会话当前的上下文历史条数。
//
// 用途：让「打断只停当前回合、**历史原样保留**」这件事**可被宿主观测** ✓
// —— 测试能直接确认「`.stop` 没把历史清掉」。
//
// 会话尚无运行时实例时返回 0。
func (r *Runtime) SessionHistoryLength(sessionID string) int {
	if !r.alive() {
		return 0
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0
	}
	return r.sys.SessionHistoryLength(sessionID)
}
