package wzai

// 本文移植 AmritaCore 的 InteractionInbox 思路：允许外部在**当前回合运行中**
// 追加用户输入（类似“补充一句/改个要求”），并在下一个安全点（下一次 planner
// 调用前，通常是两轮工具调用之间）以普通 user 消息注入上下文。
//
// 与 AmritaCore 的差异：
//   - 使用有界 FIFO（默认 8 条）而不是单槽替换，避免用户连续发两条补充时
//     前一条被静默丢弃；每条都有独立 id，Revoke 仍可精确撤销。
//   - 输入来源（provenance）记录在 SourceKind=internal，不会进入 provider
//     payload；对模型而言它仍然是一条普通 user 消息。
//   - 回合运行期间收到的 IM 私聊/提及消息会自动进入这里，在回合结束仍未
//     被消费的消息会回到正常消息队列，避免丢失（见 runtime.go）。

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

const (
	// maxPendingInteractions 限制单个会话中等待注入的补充输入条数。
	maxPendingInteractions = 8
	// maxConsumedInteractionIDs 限制保留的已消费 id 数量，用于区分
	// Revoke 的 not_found 与 too_late。
	maxConsumedInteractionIDs = 64
)

// InteractionInput 是一条等待注入运行中回合的用户补充输入。
type InteractionInput struct {
	ID        string
	Text      string
	Source    string
	CreatedAt time.Time
}

// InteractionOfferResult 是 OfferInteraction 的结果。
type InteractionOfferResult struct {
	Accepted bool
	Reason   string
	Input    InteractionInput
}

// InteractionRevokeStatus 是 RevokeInteraction 的结果。
type InteractionRevokeStatus string

const (
	// InteractionRevoked 表示待注入输入已被撤销。
	InteractionRevoked InteractionRevokeStatus = "revoked"
	// InteractionNotFound 表示从未存在过该 id。
	InteractionNotFound InteractionRevokeStatus = "not_found"
	// InteractionTooLate 表示输入已经被回合消费注入。
	InteractionTooLate InteractionRevokeStatus = "too_late"
)

type pendingInteraction struct {
	input   InteractionInput
	message *message.SessionMessage
}

type turnInteractionInbox struct {
	mu          sync.Mutex
	pending     []pendingInteraction
	consumed    []string
	consumedSet map[string]struct{}
	idCounter   uint64
}

func newTurnInteractionInbox() *turnInteractionInbox {
	return &turnInteractionInbox{consumedSet: make(map[string]struct{})}
}

func newInteractionID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "interaction-" + hex.EncodeToString(buf[:])
	}
	return "interaction-" + time.Now().Format("20060102150405.000000000")
}

func (b *turnInteractionInbox) offer(text, source string, msg *message.SessionMessage) InteractionOfferResult {
	text = strings.TrimSpace(text)
	source = strings.TrimSpace(source)
	if source == "" {
		source = "user"
	}
	if text == "" {
		return InteractionOfferResult{Accepted: false, Reason: "empty"}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) >= maxPendingInteractions {
		return InteractionOfferResult{Accepted: false, Reason: "full"}
	}
	input := InteractionInput{
		ID:        newInteractionID(),
		Text:      text,
		Source:    source,
		CreatedAt: time.Now(),
	}
	b.pending = append(b.pending, pendingInteraction{input: input, message: msg})
	return InteractionOfferResult{Accepted: true, Input: input}
}

func (b *turnInteractionInbox) revoke(id string) InteractionRevokeStatus {
	id = strings.TrimSpace(id)
	if id == "" {
		return InteractionNotFound
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, item := range b.pending {
		if item.input.ID != id {
			continue
		}
		b.pending = append(b.pending[:i], b.pending[i+1:]...)
		return InteractionRevoked
	}
	if _, ok := b.consumedSet[id]; ok {
		return InteractionTooLate
	}
	return InteractionNotFound
}

func (b *turnInteractionInbox) drain() []InteractionInput {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 {
		return nil
	}
	out := make([]InteractionInput, 0, len(b.pending))
	for _, item := range b.pending {
		out = append(out, item.input)
		b.markConsumedLocked(item.input.ID)
	}
	b.pending = nil
	return out
}

func (b *turnInteractionInbox) markConsumedLocked(id string) {
	if id == "" {
		return
	}
	if _, exists := b.consumedSet[id]; exists {
		return
	}
	b.consumedSet[id] = struct{}{}
	b.consumed = append(b.consumed, id)
	for len(b.consumed) > maxConsumedInteractionIDs {
		oldest := b.consumed[0]
		b.consumed = b.consumed[1:]
		delete(b.consumedSet, oldest)
	}
}

// reclaimMessages 取出尚未消费且带有原始 IM 消息的输入，交回正常消息队列。
// 没有原始消息的 API 输入保持在 inbox 中，等下一次回合开始再注入。
func (b *turnInteractionInbox) reclaimMessages() []*message.SessionMessage {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 {
		return nil
	}
	kept := make([]pendingInteraction, 0, len(b.pending))
	var out []*message.SessionMessage
	for _, item := range b.pending {
		if item.message == nil {
			kept = append(kept, item)
			continue
		}
		out = append(out, item.message)
	}
	b.pending = kept
	return out
}

func (b *turnInteractionInbox) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

// OfferInteraction 在回合运行中提供一条用户补充输入。
//
// 输入会在下一个安全点（下一次 planner 调用前）作为普通 user 消息进入上下文。
// 队列满时返回 Accepted=false, Reason="full"；文本为空时 Reason="empty"。
func (rt *Runtime) OfferInteraction(text, source string) InteractionOfferResult {
	if rt == nil || rt.interactionInbox == nil {
		return InteractionOfferResult{Accepted: false, Reason: "unavailable"}
	}
	return rt.interactionInbox.offer(text, source, nil)
}

// RevokeInteraction 撤销一条尚未被消费的补充输入。
func (rt *Runtime) RevokeInteraction(id string) InteractionRevokeStatus {
	if rt == nil || rt.interactionInbox == nil {
		return InteractionNotFound
	}
	return rt.interactionInbox.revoke(id)
}

// PendingInteractionCount 返回当前等待注入的补充输入条数。
func (rt *Runtime) PendingInteractionCount() int {
	if rt == nil || rt.interactionInbox == nil {
		return 0
	}
	return rt.interactionInbox.count()
}

func (rt *Runtime) offerInteractionWithMessage(text, source string, msg *message.SessionMessage) InteractionOfferResult {
	if rt == nil || rt.interactionInbox == nil {
		return InteractionOfferResult{Accepted: false, Reason: "unavailable"}
	}
	return rt.interactionInbox.offer(text, source, msg)
}

func (rt *Runtime) drainInteractionHistory() int {
	if rt == nil || rt.interactionInbox == nil {
		return 0
	}
	items := rt.interactionInbox.drain()
	for _, item := range items {
		rt.appendInteractionHistory(item.Text)
	}
	return len(items)
}

func (rt *Runtime) reclaimSteeredMessages() {
	if rt == nil || rt.interactionInbox == nil {
		return
	}
	msgs := rt.interactionInbox.reclaimMessages()
	if len(msgs) == 0 {
		return
	}
	rt.mu.Lock()
	rt.messageCache = append(rt.messageCache, msgs...)
	if excess := len(rt.messageCache) - MaxRetainedMessageCacheSize; excess > 0 {
		rt.messageCache = rt.messageCache[excess:]
		if rt.lastProcessedIdx > excess {
			rt.lastProcessedIdx -= excess
		} else {
			rt.lastProcessedIdx = 0
		}
	}
	rt.mu.Unlock()
	rt.scheduleMessageTurn()
}

// shouldSteerActiveTurn 判断当前收到的消息是否适合在运行中直接注入。
// 私聊全部注入；群聊只注入 @/提及机器人的消息，其余仍走调度器。
func (rt *Runtime) shouldSteerActiveTurn(msg *message.SessionMessage) bool {
	if msg == nil || msg.IsNotify {
		return false
	}
	if !rt.opts.IsGroupChat {
		return true
	}
	return msg.IsAt || msg.IsMentioned
}
