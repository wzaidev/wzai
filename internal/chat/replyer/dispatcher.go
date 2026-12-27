package replyer

// 回复投递的安全闸门。
//
// 本包原本只有「回复生成」侧的纯函数（提示词拼装、表达选择、风格切换），
// 真正的发送在 maisaka 推理引擎里完成，因此**没有任何一处**保证下面两条
// 硬规则，而它们一旦失守都是用户可见的事故：
//
//  1. 同一条来源消息最多回一次。重复投递（适配器重发、断线补发、
//     回合重入）如果都发出去，用户会收到两条一模一样的回复 —— 刷屏。
//  2. 会话已关闭/停止时不再发送。会话关停后残留的回复任务如果继续发，
//     用户会在一个已经结束的会话里收到「诈尸」消息；同时每次失败都
//     打一条错误日志的话，还会形成错误风暴。
//
// ReplyDispatcher 把这两条规则收敛到一个可测试的点：发送方只管投递，
// 「能不能发 / 发过没有」由这里判定。

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/contracts"
)

// maxDispatchHistory 是去重记忆的条数上限（防止无限增长）。
//
// 超出后按先进先出淘汰最老的一条：一条很久以前的消息被重复投递的概率
// 早已趋近于零，保留它没有价值。
const maxDispatchHistory = 1024

// ReplySender 投递一条回复文本。
//
// 抽象成最小接口，是为了让本包不依赖任何具体平台的发送实现，
// 也便于测试统计「到底发出去几次」。
type ReplySender interface {
	// SendReply 发送一条回复。
	// sessionID 是目标会话；text 是正文；replyTo 是被回复消息的 ID（可空）。
	SendReply(ctx context.Context, sessionID, text, replyTo string) error
}

// DedupStore 是跨进程/跨重启的回复去重持久层接缝。
//
// Reserve 必须原子：返回 false 表示该键已被另一个进程占位。
// 数据库错误不能伪装成 false，否则会误判成“已回过”并把回复永久丢掉。
type DedupStore interface {
	Reserve(ctx context.Context, sessionID, key string) (bool, error)
	Release(ctx context.Context, sessionID, key string) error
	ForgetSession(ctx context.Context, sessionID string) error
	Reset(ctx context.Context) error
}

// ReplyDispatcher 把回复意图投递出去，并守住「一条消息只回一次」与
// 「会话关了就不发」两条规则。
//
// 线程安全。
type ReplyDispatcher struct {
	mu     sync.Mutex
	sender ReplySender
	store  DedupStore // nil = 仅内存去重（兼容测试与数据库不可用时的显式降级）

	replied map[string]struct{} // 已回复的去重键
	order   []string            // 去重键的先进先出顺序
	closed  map[string]struct{} // 已关闭的会话
}

// NewReplyDispatcher 创建仅内存去重的投递器（既有行为，测试用）。
func NewReplyDispatcher(sender ReplySender) *ReplyDispatcher {
	return &ReplyDispatcher{
		sender:  sender,
		replied: make(map[string]struct{}),
		closed:  make(map[string]struct{}),
	}
}

// NewReplyDispatcherWithStore 创建持久化去重投递器。
//
// store 为 nil 时退回仅内存去重；调用方必须显式记录降级原因，
// 不能把它包装成“跨重启去重已生效”。
func NewReplyDispatcherWithStore(sender ReplySender, store DedupStore) *ReplyDispatcher {
	return &ReplyDispatcher{
		sender:  sender,
		store:   store,
		replied: make(map[string]struct{}),
		closed:  make(map[string]struct{}),
	}
}

// Dispatch 投递一次回复。
//
// targetMessageID 是被回复的来源消息 ID：同一个 ID 在同一个会话里
// 只会被投递一次。replyTo 是发送时用于「引用回复」的消息 ID（可空）。
//
// 返回值 outcome 是这次投递的**结构化结果**（contracts.DeliveryOutcome）：
//
//   - Kind=sent             → 真的发出去了；
//   - Kind=skipped          → 没有尝试发送（重复回复 / 会话已关停 / 内容为空）；
//   - Kind=failed_definite  → **确定没送到**（限流 / 5xx / 网络抖动 / 鉴权失效 …）；
//   - Kind=failed_ambiguous → **可能已经送到**（超时、回执丢失、连接中断 …）。
//
// err 只在发送失败时非空；会话已关闭属于正常跳过，返回 skipped 且不制造错误风暴。
//
// ⚠️ **去重键的记不记取决于失败类别**（这是本方法最关键的一条规则）：
//
//   - **failed_definite** ⇒ 撤销去重占位（forgetKey）⇒ **允许重发**。
//     因为确定没送到，留着键就等于把这条回复永久丢掉（限流抖动一次，回复就消失了）。
//   - **failed_ambiguous** ⇒ **保留去重占位** ⇒ **禁止重发**。
//     因为消息可能已经送达，用户再收到一遍同样的内容就是"刷屏"事故。
//     Hermes 口径：reference/hermes-agent-main/tools/bot_mode_dm.py:609-613
//     —— "Live admission outcome unknown: {cause}. Do not resend."
//
// 发送成功（或并发占位）后记账，保证同一条消息最多只发出去一次。
func (d *ReplyDispatcher) Dispatch(
	ctx context.Context, sessionID, targetMessageID, text, replyTo string,
) (contracts.DeliveryOutcome, error) {
	if d == nil {
		return contracts.DeliveryOutcome{Kind: contracts.DeliverySkipped, Reason: "投递器未初始化"}, nil
	}
	// 空回复不发：既浪费发送额度，又让用户收到一条空白消息。
	if strings.TrimSpace(text) == "" {
		return contracts.DeliveryOutcome{Kind: contracts.DeliverySkipped, Reason: "回复内容为空"}, nil
	}

	d.mu.Lock()
	if _, closed := d.closed[sessionID]; closed {
		d.mu.Unlock()
		// 会话已关闭：静默跳过，不返回错误。
		return contracts.DeliveryOutcome{Kind: contracts.DeliverySkipped, Reason: "会话已关闭"}, nil
	}
	key := dispatchKey(sessionID, targetMessageID, replyTo)
	if key != "" {
		if _, done := d.replied[key]; done {
			// 本进程已见过的键：直接跳过，不重复发送。
			d.mu.Unlock()
			return contracts.DeliveryOutcome{Kind: contracts.DeliverySkipped, Reason: "该消息已回复过"}, nil
		}
		if d.store != nil {
			// 持久层原子占位：重启前发过的键由这里挡住；
			// 数据库错误 fail closed，不发送、不假装已经去重。
			reserved, err := d.store.Reserve(ctx, sessionID, key)
			if err != nil {
				d.mu.Unlock()
				return contracts.DeliveryOutcome{
					Kind:   contracts.DeliveryFailedAmbiguous,
					Reason: "去重存储失败，无法确认是否重复",
				}, fmt.Errorf("回复去重占位失败: %w", err)
			}
			if !reserved {
				d.mu.Unlock()
				return contracts.DeliveryOutcome{
					Kind:   contracts.DeliverySkipped,
					Reason: "该回复键已被持久化去重记录占用",
				}, nil
			}
		}
		// 先占位再发送：并发投递同一条消息时，最多只有一个能发出去。
		d.markRepliedLocked(key)
	}
	sender := d.sender
	d.mu.Unlock()

	if sender == nil {
		// 没有发送器 ⇒ 什么都没发出去 ⇒ 确定未送达 ⇒ 撤销占位，允许重发。
		if err := d.forgetKey(ctx, sessionID, key); err != nil {
			return contracts.DeliveryOutcome{
				Kind:   contracts.DeliveryFailedDefinite,
				Reason: "没有可用的发送器，且撤销去重占位失败",
			}, err
		}
		return contracts.DeliveryOutcome{
			Kind:   contracts.DeliveryFailedDefinite,
			Reason: "没有可用的发送器",
		}, nil
	}
	if err := sender.SendReply(ctx, sessionID, text, replyTo); err != nil {
		outcome := ClassifyDeliveryFailure(err)
		// 只有"确定没送到"才撤销去重占位（允许重发）。
		// "可能已送到"必须保留占位（禁止重发）—— 否则用户会收到两条一样的消息。
		if outcome.Kind == contracts.DeliveryFailedDefinite {
			if releaseErr := d.forgetKey(ctx, sessionID, key); releaseErr != nil {
				return outcome, fmt.Errorf("投递失败且撤销去重占位失败: %w", releaseErr)
			}
		}
		return outcome, err
	}
	return contracts.DeliveryOutcome{Kind: contracts.DeliverySent}, nil
}

// HasDedupStore 报告是否接入了持久化去重层；生产接线测试与降级观测用。
func (d *ReplyDispatcher) HasDedupStore() bool {
	if d == nil {
		return false
	}
	return d.store != nil
}

// CloseSession 标记会话已关闭：之后的回复一律跳过。
//
// 关闭会话时清掉该会话的去重记录：会话重启后重新遇到同一条消息，
// 应当允许重新回复。持久层错误返回给调用方，不再静默吞掉。
func (d *ReplyDispatcher) CloseSession(sessionID string) error {
	if d == nil || sessionID == "" {
		return nil
	}
	d.mu.Lock()
	d.closed[sessionID] = struct{}{}
	d.forgetSessionLocked(sessionID)
	d.mu.Unlock()
	if d.store == nil {
		return nil
	}
	return d.store.ForgetSession(context.Background(), sessionID)
}

// OpenSession 重新打开会话（关闭之后又恢复）。
func (d *ReplyDispatcher) OpenSession(sessionID string) {
	if d == nil || sessionID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.closed, sessionID)
}

// IsSessionClosed 返回会话是否处于关闭状态。
func (d *ReplyDispatcher) IsSessionClosed(sessionID string) bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, closed := d.closed[sessionID]
	return closed
}

// Reset 清空全部状态（去重记录与关闭标记）；持久层错误显式返回。
func (d *ReplyDispatcher) Reset(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	d.replied = make(map[string]struct{})
	d.order = nil
	d.closed = make(map[string]struct{})
	d.mu.Unlock()
	if d.store == nil {
		return nil
	}
	return d.store.Reset(ctx)
}

// markRepliedLocked 记下一个已回复的键（调用方必须已持有锁）。
func (d *ReplyDispatcher) markRepliedLocked(key string) {
	if key == "" {
		return
	}
	if _, exists := d.replied[key]; exists {
		return
	}
	d.replied[key] = struct{}{}
	d.order = append(d.order, key)
	for len(d.order) > maxDispatchHistory {
		oldest := d.order[0]
		d.order = d.order[1:]
		delete(d.replied, oldest)
	}
}

// forgetKey 撤销一个去重占位（发送失败或没有发送器时用）。
//
// 内存与持久层都失败时必须返回错误：否则 definite 失败会被永久误判为已回过。
func (d *ReplyDispatcher) forgetKey(ctx context.Context, sessionID, key string) error {
	if key == "" {
		return nil
	}
	d.mu.Lock()
	delete(d.replied, key)
	for i, k := range d.order {
		if k == key {
			d.order = append(d.order[:i], d.order[i+1:]...)
			break
		}
	}
	store := d.store
	d.mu.Unlock()
	if store == nil {
		return nil
	}
	return store.Release(ctx, sessionID, key)
}

// forgetSessionLocked 清掉某个会话的去重记录（调用方必须已持有锁）。
func (d *ReplyDispatcher) forgetSessionLocked(sessionID string) {
	prefix := sessionID + "\x00"
	kept := d.order[:0]
	for _, key := range d.order {
		if strings.HasPrefix(key, prefix) {
			delete(d.replied, key)
			continue
		}
		kept = append(kept, key)
	}
	d.order = kept
}

// dispatchKey 构造去重键：会话 + 被回复消息 ID。
//
// 被回复消息 ID 优先用 targetMessageID；没有时退回 replyTo（引用目标）。
// 两者都没有时返回空串 —— 无法判定「是不是同一条消息」，此时不去重
// （宁可多回一次，也不要把不同消息误判成重复而漏回）。
//
// ⚠️⚠️ **这里的「退回 replyTo」是刻意的第二层兜底** ✓ ——
// 适配层（`internal/maisaka/reply_dispatch.go` 的 `replyIntent.dedupKey()` ✓）
// 已经做了一次同样的回退 ✓ ⇒ **两层在做同一件事** ✓。
//
// ⇒ **为什么保留两层** ✓：**纵深防御** ✓ —— 任何一层单独坏掉，另一层还兜着 ✓ ✓。
// ⇒ **代价（必须知道）** ✓：**一层坏掉会被另一层**掩盖** ⇒ **静默退化** ✗ ⇒
//
//	⇒ **改这里之前，先看适配层那一层** ✓（否则你可能改了半天却看不出效果 ✓ ✓）。
//
// ⇒ **怎么测才不会骗自己** ✓：**只测「发送行为」分不清是哪一层生效** ✓ ——
//
//	⇒ 必须**直接断言适配层的 `dedupKey()` 契约** ✓（见 `internal/maisaka/reply_dedup_source_test.go` ✓）
//	⇒ 否则**两层一起坏也可能照样绿** ✗✗ ✓。
func dispatchKey(sessionID, targetMessageID, replyTo string) string {
	target := strings.TrimSpace(targetMessageID)
	if target == "" {
		target = strings.TrimSpace(replyTo)
	}
	if target == "" {
		return ""
	}
	return sessionID + "\x00" + target
}
