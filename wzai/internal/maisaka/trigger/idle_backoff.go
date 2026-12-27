package trigger

// 本文件移植 src/maisaka/turn_trigger/idle_backoff.py。
//
// 维护连续空闲结束后的消息触发退避：群聊里 Planner 连续不行动时，
// 按指数退避推迟下一次触发，避免麦麦在冷场时频繁空跑。

import "math"

// IdleBackoffConfig 是空闲退避需要的配置切片，对应 Python 中读取的几个字段。
//
// 为了不依赖 internal/config（保持本包可独立测试），运行时把配置值传入。
type IdleBackoffConfig struct {
	BaseSeconds        float64 // no_action_backoff_base_seconds
	CapSeconds         float64 // no_action_backoff_cap_seconds
	StartCount         int     // no_action_backoff_start_count
	BypassPendingCount int     // no_action_backoff_bypass_pending_count
}

// IdleBackoffController 维护连续空闲结束后的消息触发退避，对应 IdleBackoffController。
type IdleBackoffController struct {
	cfg   IdleBackoffConfig
	count int
	until float64 // 退避到期时间戳（秒）；0 表示无退避
	now   func() float64
}

// NewIdleBackoffController 创建退避控制器。
//
// nowFn 用于注入可控时钟，便于测试；为 nil 时使用系统秒级时间戳。
func NewIdleBackoffController(cfg IdleBackoffConfig, nowFn func() float64) *IdleBackoffController {
	if nowFn == nil {
		nowFn = defaultNowSeconds
	}
	return &IdleBackoffController{cfg: cfg, now: nowFn}
}

// nowSeconds 返回当前秒级时间戳。
func defaultNowSeconds() float64 {
	return float64(nowUnixNano()) / 1e9
}

// Reset 清理连续空闲退避状态。
func (b *IdleBackoffController) Reset() {
	b.count = 0
	b.until = 0
}

// RecordCycleResult 按整轮结束原因维护空闲退避状态。
//
// isIdleReason 对应 mode_policy.is_idle_cycle_reason；
// isGroupSession / focusActive 由调用方传入，避免依赖 runtime。
func (b *IdleBackoffController) RecordCycleResult(cycleEndReason string, isIdleReason, isGroupSession, focusActive bool) {
	if !isIdleReason {
		b.Reset()
		return
	}
	if !isGroupSession {
		b.Reset()
		return
	}
	b.count++
	backoff := b.getBackoffSeconds()
	if backoff <= 0 {
		b.until = 0
		return
	}
	b.until = b.now() + backoff
}

// GetDelaySeconds 返回当前消息触发还需被空闲退避推迟的秒数；不退避时为 0。
//
// pendingCount 是当前待处理消息数；focusActive 为 true 时直接清除退避。
func (b *IdleBackoffController) GetDelaySeconds(pendingCount int, isGroupSession, focusActive bool) float64 {
	if focusActive {
		b.Reset()
		return 0
	}
	if !isGroupSession {
		return 0
	}
	if b.until <= 0 {
		return 0
	}
	remaining := b.until - b.now()
	if remaining <= 0 {
		b.until = 0
		return 0
	}
	if b.cfg.BypassPendingCount > 0 && pendingCount >= b.cfg.BypassPendingCount {
		return 0
	}
	return remaining
}

// Count 返回连续空闲次数（调试/展示用）。
func (b *IdleBackoffController) Count() int { return b.count }

// getBackoffSeconds 计算当前退避秒数。
func (b *IdleBackoffController) getBackoffSeconds() float64 {
	base := maxFloat64(0, b.cfg.BaseSeconds)
	cap := maxFloat64(0, b.cfg.CapSeconds)
	if base <= 0 || cap <= 0 {
		return 0
	}
	startCount := b.cfg.StartCount
	if startCount < 1 {
		startCount = 1
	}
	if b.count < startCount {
		return 0
	}
	exponent := b.count - startCount
	if exponent < 0 {
		exponent = 0
	}
	return minFloat64(cap, base*math.Pow(2, float64(exponent)))
}

func minFloat64(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
