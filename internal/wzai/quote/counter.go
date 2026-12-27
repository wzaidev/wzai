// Package quote 移植 src/maisaka/quote，管理普通收发消息的引用计数与引用概率规则。
//
// 对应 Python 文件：
//   - counter.py：按进入 runtime / 成功发送的顺序计数
//   - rules.py：群聊与私聊固定引用概率
package quote

import (
	"sync"
	"time"
)

// Context 是引用计数器快照，对应 ReplyQuoteContext。
//
// TargetDistance 为 nil 表示已确认记录过、但已离开最近 100 条窗口的目标。
type Context struct {
	TargetDistance   *int // 距离当前的消息条数；nil 表示超出窗口
	PreviousSenderID string
	PreviousSeconds  float64
	PreviousBurst    int
}

// Frequency 是引用频率档位，对应 QuoteFrequency。
type Frequency string

const (
	FrequencyNever        Frequency = "never"
	FrequencyOccasionally Frequency = "occasionally"
	FrequencyOften        Frequency = "often"
)

// Counter 按进入 runtime / 成功发送的顺序计数；普通消息只记录一次。
//
// 最近窗口只保存 100 条 ID/序号，不持有消息正文。连续条数最多保留 16。
// 对应 Python 的 ReplyQuoteCounter。
//
// 并发安全：Record 由消息泵调用（Runtime.ingestMessage，持 rt.mu），
// Snapshot 由推理轮调用（Runtime.GetReplyQuoteContext，**不持** rt.mu）——
// 两者可能并发，因此 Counter 自带互斥锁保护内部 map/slice。
type Counter struct {
	// mu 保护下面所有字段。
	mu           sync.Mutex
	sessionID    string
	positions    map[string]int // message_id -> sequence
	order        []string       // 按插入顺序，用于淘汰
	sequence     int
	senderID     string
	previousTime *time.Time
	burst        int
	recorded     map[string]bool // 外部传入的消息是否已记录（用 MessageID 区分）
}

// NewCounter 创建引用计数器。
func NewCounter(sessionID string) *Counter {
	return &Counter{
		sessionID: sessionID,
		positions: make(map[string]int),
		recorded:  make(map[string]bool),
	}
}

// Record 记录一条消息。重复记录同一 message_id 不会重复计数。
//
// 对应 Python 的 ReplyQuoteCounter.record。
// receivedAt 为 nil 时使用 timestamp 作为活跃时间（出站消息没有 received_at）。
func (c *Counter) Record(messageID, senderID string, timestamp time.Time, receivedAt *time.Time, isNotify bool) {
	if messageID == "" || isNotify {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.recorded[messageID] {
		return
	}

	if _, ok := c.positions[messageID]; ok {
		c.recorded[messageID] = true
		return
	}

	c.sequence++
	c.positions[messageID] = c.sequence
	c.order = append(c.order, messageID)
	c.recorded[messageID] = true
	if len(c.order) > 100 {
		old := c.order[0]
		c.order = c.order[1:]
		delete(c.positions, old)
	}

	if senderID == c.senderID {
		c.burst = minInt(16, c.burst+1)
	} else {
		c.burst = 1
	}
	c.senderID = senderID
	if receivedAt != nil {
		c.previousTime = receivedAt
	} else {
		t := timestamp
		c.previousTime = &t
	}
}

// Snapshot 返回目标消息的引用上下文；目标未记录或超出窗口返回 nil。
//
// 对应 Python 的 ReplyQuoteCounter.snapshot。
// now 用于计算距上一条消息的秒数；为 nil 时使用当前时间。
func (c *Counter) Snapshot(targetMessageID string, now *time.Time) *Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	pos, ok := c.positions[targetMessageID]
	if !ok {
		return nil
	}
	if c.previousTime == nil {
		return nil
	}
	currentTime := time.Now()
	if now != nil {
		currentTime = *now
	}
	distance := c.sequence - pos
	ctx := &Context{
		PreviousSenderID: c.senderID,
		PreviousSeconds:  maxFloat64(0, currentTime.Sub(*c.previousTime).Seconds()),
		PreviousBurst:    c.burst,
	}
	if distance < 100 {
		d := distance
		ctx.TargetDistance = &d
	} else {
		ctx.TargetDistance = nil
	}
	return ctx
}

// ---- rules.go 内容 ----
