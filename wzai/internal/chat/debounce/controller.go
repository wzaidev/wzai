// Package debounce 移植 Python 版 src/chat/debounce/*。
//
// 固定消息防抖：安静/活跃开批，同人/换人续发，图片与表情包特殊处理。
// 一个运行时一个实例；本包只管理防抖状态，不启动后台任务或调用外部接口。
package debounce

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// DebounceMode 是防抖档位。
type DebounceMode string

// 防抖档位常量。
const (
	ModeOff     DebounceMode = "off"
	ModeFast    DebounceMode = "fast"
	ModeNatural DebounceMode = "natural"
	ModeSteady  DebounceMode = "steady"
)

// WaitTimes 是一档防抖的等待秒数。
//
// 对应 Python：controller.WaitTimes。
type WaitTimes struct {
	Quiet           float64
	Active          float64
	SameAuthor      float64
	DifferentAuthor float64
}

// WaitProfiles 是三档等待时间，与 Python WAIT_PROFILES 完全一致。
var WaitProfiles = map[DebounceMode]WaitTimes{
	ModeFast:    {Quiet: 1.0, Active: 3.0, SameAuthor: 1.0, DifferentAuthor: 0.5},
	ModeNatural: {Quiet: 2.0, Active: 5.0, SameAuthor: 2.0, DifferentAuthor: 0.5},
	ModeSteady:  {Quiet: 4.0, Active: 7.0, SameAuthor: 4.0, DifferentAuthor: 2.0},
}

// 防抖规则常量。
const (
	QuietThreshold   = 30.0
	BareImageMinWait = 4.0
	BatchLimit       = 8.0
	MentionLimit     = 1.0
)

// NormalizeMode 把配置字符串归一化为防抖档位；未知值按自然档处理。
func NormalizeMode(mode string) DebounceMode {
	switch DebounceMode(strings.ToLower(strings.TrimSpace(mode))) {
	case ModeOff:
		return ModeOff
	case ModeFast:
		return ModeFast
	case ModeSteady:
		return ModeSteady
	default:
		return ModeNatural
	}
}

// ObserveInput 是一次消息观察输入。
type ObserveInput struct {
	Author      string
	IsBareImage bool
	IsPureEmoji bool
	AtBot       bool
	// ReceivedAt 是消息实际接收时间（秒），用于扣除预处理耗时。
	ReceivedAt float64
	// WallTime 是当前墙钟时间（秒）。
	WallTime float64
	// Now 是当前单调时钟时间（秒）。
	Now  float64
	Mode DebounceMode
}

// MessageDebouncer 是单个运行时的防抖状态。
//
// 对应 Python：controller.MessageDebouncer。
type MessageDebouncer struct {
	mu sync.Mutex

	first       *float64
	lastArrival *float64
	lastAuthor  *string
	deadline    *float64
	urgent      *float64

	changed chan struct{}
}

// NewMessageDebouncer 创建防抖器。
func NewMessageDebouncer() *MessageDebouncer {
	return &MessageDebouncer{changed: make(chan struct{})}
}

// Deadline 返回当前批次的单调时钟截止时间。
func (d *MessageDebouncer) Deadline() (float64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.deadline == nil {
		return 0, false
	}
	return *d.deadline, true
}

// Changed 返回一个在状态变化时关闭的通道，用于替代 Python 的 asyncio.Event。
func (d *MessageDebouncer) Changed() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.changed
}

// Wait 等待状态变化或 ctx 取消；返回 true 表示被变化唤醒。
func (d *MessageDebouncer) Wait(ctx context.Context) bool {
	ch := d.Changed()
	select {
	case <-ctx.Done():
		return false
	case <-ch:
		return true
	}
}

// Observe 更新截止时间并返回本次规则说明。
//
// 对应 Python：MessageDebouncer.observe。预处理耗时也占用 8 秒/1 秒上限。
func (d *MessageDebouncer) Observe(in ObserveInput) string {
	d.mu.Lock()
	defer d.mu.Unlock()

	mode := NormalizeMode(string(in.Mode))
	if mode == ModeOff {
		d.signalLocked()
		return "防抖已关闭，沿用原有等待逻辑"
	}
	waits, ok := WaitProfiles[mode]
	if !ok {
		waits = WaitProfiles[ModeNatural]
	}

	arrival := in.Now - maxFloat(0, in.WallTime-in.ReceivedAt)
	previousArrival := d.lastArrival
	previousAuthor := d.lastAuthor
	if d.lastArrival != nil {
		arrival = maxFloat(arrival, *d.lastArrival)
	}
	arrivalCopy := arrival
	d.lastArrival = &arrivalCopy
	authorCopy := in.Author
	d.lastAuthor = &authorCopy

	newBatch := d.first == nil
	if newBatch {
		firstCopy := arrival
		d.first = &firstCopy
	}

	if in.AtBot {
		urgent := in.Now - maxFloat(0, in.WallTime-in.ReceivedAt) + MentionLimit
		if d.urgent == nil || urgent < *d.urgent {
			urgentCopy := urgent
			d.urgent = &urgentCopy
		}
	}

	reason := ""
	if d.deadline == nil || *d.deadline > in.Now {
		reasons := make([]string, 0, 4)
		limit := *d.first + BatchLimit
		if d.urgent != nil {
			limit = minFloat(limit, *d.urgent)
		}

		var wait float64
		if newBatch {
			active := previousArrival != nil && arrival-*previousArrival <= QuietThreshold
			if active {
				wait = waits.Active
				reasons = append(reasons, "活跃开批 "+formatSeconds(wait)+" 秒")
			} else {
				wait = waits.Quiet
				reasons = append(reasons, "安静开批 "+formatSeconds(wait)+" 秒")
			}
			if in.IsBareImage {
				reasons = append(reasons, "裸图开批至少 4 秒")
				wait = maxFloat(wait, BareImageMinWait)
			}
		} else {
			if previousAuthor != nil && in.Author == *previousAuthor {
				wait = waits.SameAuthor
				reasons = append(reasons, "同人续发 "+formatSeconds(wait)+" 秒")
			} else {
				wait = waits.DifferentAuthor
				reasons = append(reasons, "换人 "+formatSeconds(wait)+" 秒")
			}
		}

		candidate := arrival + wait
		// 纯表情包仍可把截止时间提前，但不能在已有批次上继续续长。
		if in.IsPureEmoji && !newBatch {
			reasons = append(reasons, "纯表情包不延长等待")
			candidate = minFloat(candidate, *d.deadline)
		}
		if candidate > *d.first+BatchLimit {
			reasons = append(reasons, "受整批 8 秒上限限制")
		}
		if d.urgent != nil && candidate > *d.urgent {
			reasons = append(reasons, "受@或提及 1 秒上限限制")
		}
		finalDeadline := minFloat(candidate, limit)
		d.deadline = &finalDeadline
		reason = strings.Join(reasons, "；")
	} else {
		reason = "批次已到期，不再延长等待"
	}

	d.signalLocked()
	return reason
}

// Consume 表示本批消息已收走；只保留上一条的时间和发言人，用于下一批判断。
//
// 对应 Python：MessageDebouncer.consume。
func (d *MessageDebouncer) Consume() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.first = nil
	d.deadline = nil
	d.urgent = nil
	d.signalLocked()
}

// Reset 清空全部状态（会话关闭时使用）。
func (d *MessageDebouncer) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.first = nil
	d.lastArrival = nil
	d.lastAuthor = nil
	d.deadline = nil
	d.urgent = nil
	d.signalLocked()
}

func (d *MessageDebouncer) signalLocked() {
	close(d.changed)
	d.changed = make(chan struct{})
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func formatSeconds(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
}
