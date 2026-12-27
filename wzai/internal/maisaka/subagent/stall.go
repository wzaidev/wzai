package subagent

// 本文件实现子代理的「心跳 / 停滞检测」（对应 Hermes 的心跳停滞监控）。
//
// 口径**完全照抄** Hermes（reference/hermes-agent-main/tools/delegate_tool.py:107-117 ✓）：
//
//	_HEARTBEAT_INTERVAL = 30                 # 心跳周期（秒）
//	_HEARTBEAT_STALE_CYCLES_IDLE = 15        # 15 × 30s = 450s 闲置 ⇒ 判定停滞
//	_HEARTBEAT_STALE_CYCLES_IN_TOOL = 40     # 40 × 30s = 1200s 卡在同一个工具 ⇒ 判定停滞
//	_STALE_RESULT_GRACE_SECONDS = 2.0        # 判定停滞后再宽限 2s 收集真实结果
//
// Hermes 的判定口径（tools/delegate_tool_child_run.py:357-400 ✓ 与
// tools/async_delegation.py:1203-1238 ✓）：
// 一次心跳周期里，只要 (轮次, 当前工具, 活动时间) 三者**任意一个**推进了，
// 就把「停滞计数」清零；三个都冻结才累加停滞计数。阈值按「是否卡在工具里」
// 分档：闲置 450s / 工具内 1200s。
//
// ⚠️ **绝不用 time.Sleep 轮询** ✓：本实现用**事件驱动**的 time.AfterFunc ✓
// ——每次进展汇报都重新挂一次到期定时器 ⇒ 不轮询、不空转、每个等待都有界 ✓。
//
// ⚠️ **阈值与时钟必须可注入** ✓（见 StallConfig ✓）：测试可以注入假时钟，
// 于是**不必真的等 450 秒** ✓。

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// ---- Hermes 阈值（照抄 reference/hermes-agent-main/tools/delegate_tool.py:107-117）----

const (
	// HeartbeatInterval 是 Hermes 的心跳周期（_HEARTBEAT_INTERVAL = 30 秒）。
	//
	// Hermes 用它做**周期采样**；本实现改用事件驱动的定时器（语义等价，
	// 但没有轮询开销 ✓），因此这里只保留口径说明。
	HeartbeatInterval = 30 * time.Second
	// IdleStallTimeout 是「闲置」停滞阈值：15 个心跳周期 = 450 秒
	// （Hermes _HEARTBEAT_STALE_CYCLES_IDLE = 15 ✓）。
	IdleStallTimeout = 450 * time.Second
	// ToolStallTimeout 是「在途调用」停滞阈值：40 个心跳周期 = 1200 秒
	// （Hermes _HEARTBEAT_STALE_CYCLES_IN_TOOL = 40 ✓）。
	//
	// ⚠️ Hermes 的 1200s 口径是「卡在同一个工具里」✓；本实现把它扩展到
	// **任何在途调用**（模型请求 / 工具执行）✓ —— 理由：Hermes 明确说
	// 「慢模型不算闲置」（模型等待会刷新活动时间 ✓），所以在途调用必须用
	// **宽阈值** ⇒ 慢模型不会被误杀 ✓（误杀比漏杀更糟 ✓）。
	ToolStallTimeout = 1200 * time.Second
	// StaleResultGrace 是判定停滞后等待真实结果落地的宽限期。
	// 协作取消与槽位释放不等待这段时间；只有真实、非空且未报错的结果可被收回。
	StaleResultGrace = 2 * time.Second
)

// ---- 可注入的时钟与阈值 ----

// Timer 是一次性定时器（对应 time.Timer 的 Stop 语义）。
type Timer interface {
	// Stop 取消定时器；返回 false 表示定时器已经触发过。
	Stop() bool
}

// Clock 抽象「现在」与「延时回调」，让停滞检测的时钟**可注入** ✓。
//
// 生产用 RealClock（底层是 time.AfterFunc ✓）；测试注入假时钟 ⇒ 不真的等 450 秒 ✓。
type Clock interface {
	// Now 返回当前时间。
	Now() time.Time
	// AfterFunc 在 d 之后回调 f，返回的 Timer 可以取消它。
	AfterFunc(d time.Duration, f func()) Timer
}

// realClock 是基于 time 的真实时钟实现。
type realClock struct{}

// Now 返回当前时间。
func (realClock) Now() time.Time { return time.Now() }

// AfterFunc 用 time.AfterFunc 安排延时回调（**不用 time.Sleep 轮询** ✓）。
func (realClock) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }

// RealClock 返回真实时钟。
func RealClock() Clock { return realClock{} }

// StallConfig 是停滞检测的阈值与时钟配置（全部可注入 ✓）。
type StallConfig struct {
	// IdleTimeout 是闲置（两轮之间无进展）阈值；<=0 时用 IdleStallTimeout（450s）。
	IdleTimeout time.Duration
	// ToolTimeout 是在途调用（模型请求 / 工具执行）阈值；<=0 时用 ToolStallTimeout（1200s）。
	ToolTimeout time.Duration
	// Clock 是时钟；nil 时用 RealClock。
	Clock Clock
}

// normalized 补齐缺省值（阈值与时钟都必须是可用的 ✓）。
func (c StallConfig) normalized() StallConfig {
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = IdleStallTimeout
	}
	if c.ToolTimeout <= 0 {
		c.ToolTimeout = ToolStallTimeout
	}
	if c.Clock == nil {
		c.Clock = RealClock()
	}
	return c
}

// DefaultStallConfig 返回 Hermes 口径的默认配置（450s / 1200s ✓）。
func DefaultStallConfig() StallConfig {
	return StallConfig{
		IdleTimeout: IdleStallTimeout,
		ToolTimeout: ToolStallTimeout,
		Clock:       RealClock(),
	}
}

// ---- 进展信号 ----

// ProgressReporter 是子代理向监督者汇报进展的接口（= 心跳信号 ✓）。
//
// Hermes 用 (轮次, 当前工具, 活动时间) 三元组判定停滞 ✓，这里一一对应。
type ProgressReporter interface {
	// RoundStart 报告一次模型请求开始（进入「在途调用」档位 ⇒ 宽阈值 ✓）。
	RoundStart(iteration int)
	// RoundEnd 报告一次模型请求结束（轮次推进 ⇒ 进展 ✓）。
	RoundEnd(iteration int)
	// ToolStart 报告开始执行某个工具（进入「在途调用」档位 ⇒ 宽阈值 ✓）。
	ToolStart(name string)
	// ToolEnd 报告某个工具执行结束（回到「闲置」档位 ⇒ 严阈值 ✓）。
	ToolEnd(name string)
}

type progressReporterKey struct{}

// WithProgressReporter 把进展汇报器挂到 ctx 上。
//
// 监督者（任务管理器）创建 ctx 时注入 ✓；子代理循环（RunRounds ✓）
// 在每轮 / 每个工具处汇报 ⇒ 监督者据此判断「有没有在动」✓。
func WithProgressReporter(ctx context.Context, r ProgressReporter) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, progressReporterKey{}, r)
}

// ProgressReporterFrom 从 ctx 里取进展汇报器；没有则返回 nil（调用方自行跳过）。
func ProgressReporterFrom(ctx context.Context) ProgressReporter {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(progressReporterKey{}).(ProgressReporter)
	return r
}

// ---- 停滞看门狗 ----

// phase 是子代理当前所处的阶段（决定用哪一档阈值 ✓）。
type phase int

const (
	// phaseIdle 是两轮之间的空闲阶段（严阈值 450s ✓）。
	phaseIdle phase = iota
	// phaseModel 是模型请求在途（宽阈值 1200s ✓）。
	phaseModel
	// phaseTool 是工具执行在途（宽阈值 1200s ✓）。
	phaseTool
)

// StallWatchdog 监督一个子代理：长时间没有进展就判定「卡住了」并回调 onStall。
//
// 它同时实现 ProgressReporter ⇒ 子代理循环只需把进展报给它即可 ✓。
type StallWatchdog struct {
	cfg StallConfig

	mu           sync.Mutex
	phase        phase
	toolName     string
	lastActivity time.Time
	timer        Timer
	started      bool
	stopped      bool
	stalled      bool
	reason       string
	onStall      func(reason string)
}

// NewStallWatchdog 创建看门狗。
//
// onStall 在判定停滞时被调用（**在看门狗自己的锁之外**调用 ✓，
// 避免与调用方的锁互相咬死）。
func NewStallWatchdog(cfg StallConfig, onStall func(reason string)) *StallWatchdog {
	return &StallWatchdog{cfg: cfg.normalized(), onStall: onStall}
}

// Start 启动看门狗：记录起始活动时间并挂上第一只定时器。
func (w *StallWatchdog) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started || w.stopped {
		return
	}
	w.started = true
	w.lastActivity = w.cfg.Clock.Now()
	w.armLocked(w.timeoutLocked())
}

// Stop 停止看门狗（子代理已结算时调用 ⇒ 释放定时器 ✓）。
func (w *StallWatchdog) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

// Stalled 报告是否已判定停滞（测试与状态展示用）。
func (w *StallWatchdog) Stalled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stalled
}

// StallReason 返回停滞原因（未停滞时为空串）。
func (w *StallWatchdog) StallReason() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reason
}

// RoundStart 实现 ProgressReporter：进入模型请求。
func (w *StallWatchdog) RoundStart(iteration int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.stalled {
		return
	}
	w.phase = phaseModel
	w.toolName = ""
	w.progressLocked()
}

// RoundEnd 实现 ProgressReporter：模型请求结束 ⇒ 回到空闲阶段（有进展 ✓）。
func (w *StallWatchdog) RoundEnd(iteration int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.stalled {
		return
	}
	w.phase = phaseIdle
	w.toolName = ""
	w.progressLocked()
}

// ToolStart 实现 ProgressReporter：开始执行工具 ⇒ 进入「在途调用」档位。
func (w *StallWatchdog) ToolStart(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.stalled {
		return
	}
	w.phase = phaseTool
	w.toolName = name
	w.progressLocked()
}

// ToolEnd 实现 ProgressReporter：工具执行结束 ⇒ 回到空闲阶段。
func (w *StallWatchdog) ToolEnd(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.stalled {
		return
	}
	w.phase = phaseIdle
	w.toolName = ""
	w.progressLocked()
}

// progressLocked 记一次进展并重新挂上到期定时器（**事件驱动** ✓，不轮询 ✓）。
func (w *StallWatchdog) progressLocked() {
	w.lastActivity = w.cfg.Clock.Now()
	w.armLocked(w.timeoutLocked())
}

// armLocked 挂上到期定时器（给定延时）；已挂着的先取消 ✓。
func (w *StallWatchdog) armLocked(after time.Duration) {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if after < 0 {
		after = 0
	}
	w.timer = w.cfg.Clock.AfterFunc(after, w.onDeadline)
}

// timeoutLocked 返回当前档位的停滞阈值。
//
// ⚠️ 与 Hermes 一致：卡在工具里（或模型请求在途）用 1200s，
// 两轮之间的闲置用 450s ✓。
func (w *StallWatchdog) timeoutLocked() time.Duration {
	switch w.phase {
	case phaseModel, phaseTool:
		return w.cfg.ToolTimeout
	default:
		return w.cfg.IdleTimeout
	}
}

// onDeadline 是到期回调：判断这段时间到底有没有进展。
func (w *StallWatchdog) onDeadline() {
	w.mu.Lock()
	if w.stopped || w.stalled {
		w.mu.Unlock()
		return
	}
	timeout := w.timeoutLocked()
	elapsed := w.cfg.Clock.Now().Sub(w.lastActivity)
	if elapsed < timeout {
		// 还有余量（阈值档位可能变了）⇒ 按剩余时间重新挂表，继续观察。
		//
		// ⚠️ **不能**在这里刷新 lastActivity ✓ —— 那会把「一直没进展」
		// 伪装成「刚刚有进展」⇒ 停滞永远判不出来 ✗。
		w.armLocked(timeout - elapsed)
		w.mu.Unlock()
		return
	}
	w.stalled = true
	w.reason = w.reasonLocked(elapsed)
	reason := w.reason
	onStall := w.onStall
	w.mu.Unlock()

	// 回调在锁外触发 ✓（调用方可能要拿自己的锁）。
	if onStall != nil {
		onStall(reason)
	}
}

// reasonLocked 拼出停滞原因（供状态展示与日志）。
func (w *StallWatchdog) reasonLocked(elapsed time.Duration) string {
	switch w.phase {
	case phaseTool:
		return fmt.Sprintf("工具 %s 内 %.0f 秒无进展", w.toolName, elapsed.Seconds())
	case phaseModel:
		return fmt.Sprintf("模型请求 %.0f 秒无进展", elapsed.Seconds())
	default:
		return fmt.Sprintf("闲置 %.0f 秒无进展", elapsed.Seconds())
	}
}
