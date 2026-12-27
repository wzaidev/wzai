package sendservice

// 本文件实现**投递账本**：把每一次投递尝试记下来，让人能事后核对。
//
// 为什么需要它：一次投递失败之后，如果结果是 **failed_ambiguous**
// （可能已送达），我们**禁止重发**（重发 = 用户收到两条一样的消息）✓ ——
// 但"不重发"不等于"只能静静丢掉"。没有账本的话，这类消息就是**静默丢失**：
// 没人知道有几条、也不知道哪条、更没法核对平台到底收没收到。
//
// ⚠️ **账本记的是"我们做了什么"，不是"平台收到了什么"** ——
// 这两件事**不是一回事**：
//
//   - 账本里 sent ⇒ **我们把消息交给了平台，并拿到了平台消息 ID**；
//   - 平台是否真的把它显示给用户，**平台没有接口能告诉我们**
//     （见 internal/platformio/driver.go 的 Driver 接口：只有 SendOutbound，
//     没有任何"按消息 ID 查投递状态"的能力）。
//
// ⇒ 所以账本的定位是**证据链**（我们做过什么、结果如何），不是**平台回执**。
// 它把"可能已送达"从"盲目"变成"有据可查"：人工核对时能查到
// 「这条消息我们在 12:03:04 试过一次，平台回了消息 ID 12345，结果是超时」
// —— 而不是只看到一句"发送失败"。
//
// ⚠️ **有界**：这是内存里的**环形账本**，条数有上限，超出淘汰最老的 ——
// 绝不能变成第二张无界增长的表。

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maibot/maibot/internal/contracts"
)

// DefaultLedgerMaxEntries 是投递账本的默认条数上限。
//
// 有界是硬要求：账本是"最近发生过什么"的索引，不是永久审计库
// （永久的那一份在**日志**里 —— 每次投递尝试都会写一行带投递标识的日志 ✓）。
const DefaultLedgerMaxEntries = 512

// DeliveryLedgerEntry 是一次投递尝试的记录。
//
// ⚠️ JSON tag 是**snake_case** ✓ —— 这份记录会经 WebUI 的
// `/api/delivery/*` 路由直接序列化给前端 ✓ ⇒ 必须与其它 API 的字段风格一致 ✓
// （否则同一个响应里一半 snake_case、一半 PascalCase ✗）。
type DeliveryLedgerEntry struct {
	// DeliveryID 是这次投递的标识（一次投递调用一个，跨分段/重试保持不变）。
	DeliveryID string `json:"delivery_id"`
	// MessageID 是平台返回的消息 ID（只有成功时才有）。
	MessageID string `json:"message_id"`
	// Target 是投递目标（会话 ID）。
	Target string `json:"target"`
	// Kind 是这次尝试的结果类别（sent / failed_definite / failed_ambiguous）。
	Kind contracts.DeliveryKind `json:"kind"`
	// Reason 是人类可读的原因（不含凭据）。
	Reason string `json:"reason"`
	// Retryable 这次失败是否属于瞬时错误。
	Retryable bool `json:"retryable"`
	// Attempt 是这是这次投递的第几次尝试（1 起）。
	Attempt int `json:"attempt"`
	// Segment 是这次尝试对应第几段（1 起；未分段时为 1）。
	Segment int `json:"segment"`
	// Total 是总段数（未分段时为 1）。
	Total int `json:"total"`
	// At 是记录时间。
	At time.Time `json:"at"`

	// resumeToken 是这条记录对应的**续传材料**（不透明随机串）。
	//
	// ⚠️ **刻意不导出** ⇒ 它不会进 JSON、不会进日志 ⇒
	// 对外只暴露「这条投递可以续传」这个事实 ✓
	//（续传按**投递标识**触发 ⇒ 人根本不需要看见这个 token ✓）。
	resumeToken string
	// segmentRefs 是各段的引用信息（序号/标识/长度；**没有正文** ✓）。
	//
	// ⚠️ 同样不导出 ⇒ 不进 JSON ✓（正文更是永远不进 ✓）。
	segmentRefs []contracts.SegmentRef
}

// PendingResume 是一条**待人工续传**的投递。
//
// ⚠️ **不含正文** ✓：只有计数、元数据与「能不能续传」的事实 ✓。
type PendingResume struct {
	// DeliveryID 是投递标识（**续传就按它触发** ✓）。
	DeliveryID string `json:"delivery_id"`
	// SessionID 是投递目标（会话 ID）。
	SessionID string `json:"session_id"`
	// Delivered 是**已经确认送达**的段数（续传从这一段之后接着发 ✓）。
	Delivered int `json:"delivered"`
	// Total 是总段数。
	Total int `json:"total"`
	// Kind 是这次失败的结果类别（一般是 failed_ambiguous ✓）。
	Kind contracts.DeliveryKind `json:"kind"`
	// Reason 是人类可读的原因（不含凭据）。
	Reason string `json:"reason"`
	// At 是记录时间。
	At time.Time `json:"at"`

	// token / refs 是**内部材料**（不导出 ⇒ 不会进 JSON ✓）。
	token string
	refs  []contracts.SegmentRef
}

// DeliveryLedger 是**有界**的投递账本（线程安全）。
type DeliveryLedger struct {
	mu      sync.Mutex
	max     int
	entries []DeliveryLedgerEntry
	now     func() time.Time
	seq     atomic.Uint64
}

// NewDeliveryLedger 创建一个有界账本（maxEntries <= 0 用默认值）。
func NewDeliveryLedger(maxEntries int) *DeliveryLedger {
	if maxEntries <= 0 {
		maxEntries = DefaultLedgerMaxEntries
	}
	return &DeliveryLedger{
		max: maxEntries,
		now: time.Now,
	}
}

// NewDeliveryID 生成一个投递标识（一次投递调用一个）。
//
// 标识里带目标与时间 ⇒ 人工在日志里一眼能认出是哪条消息 ✓。
func (l *DeliveryLedger) NewDeliveryID(target string) string {
	l.mu.Lock()
	now := l.now()
	l.mu.Unlock()
	return fmt.Sprintf("%s-%d-%d", target, now.UnixNano(), l.seq.Add(1))
}

// Record 记一条投递尝试。
//
// 超出条数上限时**淘汰最老的**（环形账本 ⇒ 内存有界 ✓）。
func (l *DeliveryLedger) Record(entry DeliveryLedgerEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if entry.At.IsZero() {
		entry.At = l.now()
	}
	l.entries = append(l.entries, entry)
	// 有界：超出上限就淘汰最老的。
	for len(l.entries) > l.max {
		l.entries = l.entries[1:]
	}
}

// Lookup 按投递标识查出这次投递的全部尝试记录（按记录顺序）。
//
// ⚠️ 这是**纯读**：查账本**绝不会**触发任何投递 ——
// 查账本是为了核对，不是为了"顺手再发一次"。
func (l *DeliveryLedger) Lookup(deliveryID string) []DeliveryLedgerEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []DeliveryLedgerEntry
	for _, e := range l.entries {
		if e.DeliveryID == deliveryID {
			out = append(out, e)
		}
	}
	return out
}

// RecentAmbiguous 返回最近的**不确定**投递记录（最新的在前）。
//
// 这是给**人**看的入口（WebUI 面板 / 命令 / 日志核对）：
// 「哪些消息的结果是不确定的、可能已经送达但我们没重发」。
func (l *DeliveryLedger) RecentAmbiguous(limit int) []DeliveryLedgerEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []DeliveryLedgerEntry
	for i := len(l.entries) - 1; i >= 0; i-- {
		if l.entries[i].Kind != contracts.DeliveryFailedAmbiguous {
			continue
		}
		out = append(out, l.entries[i])
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// AttachResume 给这次投递的**最新一条**记录补上续传材料（token + 段引用；**没有正文** ✓）。
//
// 为什么记在账本里：账本已经回答了「我们做过什么」⇒ 再补一句
// 「这条还能人工续传」⇒ 人就有地方看到并**点一下** ✓（自动重发是红线 ✗）。
//
// 找不到记录时**静默忽略**：账本是有界的，记录可能已被淘汰 ——
// 那时人点了续传也拿不到暂存（fail closed ✓ ⇒ 一条都不发 ✓）。
func (l *DeliveryLedger) AttachResume(deliveryID, token string, refs []contracts.SegmentRef) {
	if l == nil || deliveryID == "" || token == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.entries) - 1; i >= 0; i-- {
		if l.entries[i].DeliveryID != deliveryID {
			continue
		}
		l.entries[i].resumeToken = token
		l.entries[i].segmentRefs = append([]contracts.SegmentRef(nil), refs...)
		return
	}
}

// PendingResume 按投递标识查「可续传」的投递材料（**纯读** ✓：查 ≠ 发 ✓）。
//
// 查不到 ⇒ 这条投递不是部分投递（或材料已被淘汰）⇒ **不可续传** ✓。
func (l *DeliveryLedger) PendingResume(deliveryID string) (PendingResume, bool) {
	if l == nil || deliveryID == "" {
		return PendingResume{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.entries) - 1; i >= 0; i-- {
		e := l.entries[i]
		if e.DeliveryID != deliveryID || e.resumeToken == "" {
			continue
		}
		return pendingResumeOf(e), true
	}
	return PendingResume{}, false
}

// RecentResumable 列出最近的「可续传」投递（最新的在前；给页面展示 ✓）。
//
// ⚠️ **纯读** ✓：列出来**绝不会**触发任何投递 ✓（只有人点「续传」才会发 ✓）。
func (l *DeliveryLedger) RecentResumable(limit int) []PendingResume {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []PendingResume
	for i := len(l.entries) - 1; i >= 0; i-- {
		e := l.entries[i]
		if e.resumeToken == "" {
			continue
		}
		out = append(out, pendingResumeOf(e))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// pendingResumeOf 把一条账本记录转成「待人工续传」的视图（**纯读** ✓）。
func pendingResumeOf(e DeliveryLedgerEntry) PendingResume {
	return PendingResume{
		DeliveryID: e.DeliveryID,
		SessionID:  e.Target,
		Delivered:  deliveredSegments(e.Segment),
		Total:      e.Total,
		Kind:       e.Kind,
		Reason:     e.Reason,
		At:         e.At,
		token:      e.resumeToken,
		refs:       append([]contracts.SegmentRef(nil), e.segmentRefs...),
	}
}

// deliveredSegments 从失败段的序号推出「已确认送达」的段数。
//
// 失败发生在第 Segment 段 ⇒ 前面 Segment-1 段都**已经确认送达** ✓
// （已送达的段**绝不重发** ✓ —— 这是续传的第一条红线）。
func deliveredSegments(segment int) int {
	if segment <= 1 {
		return 0
	}
	return segment - 1
}

// Len 返回当前记录条数。
func (l *DeliveryLedger) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// Cap 返回条数上限。
func (l *DeliveryLedger) Cap() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.max
}
