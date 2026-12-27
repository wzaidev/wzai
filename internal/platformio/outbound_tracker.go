package platformio

import (
	"container/heap"
	"fmt"
	"sync"
	"time"
)

// PendingOutboundRecord 表示一条仍在等待完成的出站投递记录。
//
// 对应 Python：outbound_tracker.py 的 PendingOutboundRecord。
type PendingOutboundRecord struct {
	// InternalMessageID 是正在跟踪的内部 SessionMessage.message_id。
	InternalMessageID string
	// RouteKey 是该出站投递开始时使用的路由键。
	RouteKey RouteKey
	// DriverID 是负责这次出站投递的驱动 ID。
	DriverID string
	// CreatedAt 是开始跟踪时记录的时间戳。
	CreatedAt time.Time
	// ExpiresAt 是该待完成记录预计过期的时间戳。
	ExpiresAt time.Time
	// Metadata 是与待完成记录一同保留的额外 Broker 侧元数据。
	Metadata map[string]any
}

// StoredDeliveryReceipt 表示一条已完成并暂存的出站回执。
//
// 对应 Python：outbound_tracker.py 的 StoredDeliveryReceipt。
type StoredDeliveryReceipt struct {
	// Receipt 是规范化后的出站投递回执。
	Receipt DeliveryReceipt
	// StoredAt 是回执被写入索引时的时间戳。
	StoredAt time.Time
	// ExpiresAt 是该回执索引预计过期的时间戳。
	ExpiresAt time.Time
}

// OutboundTracker 统一跟踪出站消息的 pending 状态与最终回执。
//
// 对应 Python：outbound_tracker.py 的 OutboundTracker。
//
// 主要用于解决出站消息在发送过程中“状态散落在不同路径里”的问题：
//   - 发送开始后，需要在最终回执返回前保留一份 pending 状态
//   - 平台返回 external_message_id 后，需要保留一段时间的回执索引
type OutboundTracker struct {
	mu  sync.Mutex
	ttl time.Duration
	now func() time.Time // 单调时钟注入点，测试用

	pending        map[pendingKey]*PendingOutboundRecord
	pendingExpire  pendingExpireHeap
	receiptsByExt  map[string]*StoredDeliveryReceipt
	receiptExpires receiptExpireHeap
}

// pendingKey 是单条出站跟踪记录的唯一键：(internal_message_id, driver_id)。
type pendingKey struct {
	internalMessageID string
	driverID          string
}

// NewOutboundTracker 初始化出站跟踪器。
//
// 对应 Python：OutboundTracker.__init__。ttlSeconds <= 0 时报错。
func NewOutboundTracker(ttl time.Duration) (*OutboundTracker, error) {
	if ttl <= 0 {
		return nil, fmt.Errorf("ttl_seconds 必须大于 0")
	}
	return &OutboundTracker{
		ttl:            ttl,
		now:            time.Now,
		pending:        make(map[pendingKey]*PendingOutboundRecord),
		pendingExpire:  pendingExpireHeap{},
		receiptsByExt:  make(map[string]*StoredDeliveryReceipt),
		receiptExpires: receiptExpireHeap{},
	}, nil
}

// BeginTracking 开始跟踪一次出站投递。
//
// 对应 Python：OutboundTracker.begin_tracking。同一个 (internal_message_id,
// driver_id) 组合已存在未完成记录时报错。
func (t *OutboundTracker) BeginTracking(internalMessageID string, routeKey RouteKey, driverID string, metadata map[string]any) (*PendingOutboundRecord, error) {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()

	t.cleanupExpiredLocked(now)
	key := pendingKey{internalMessageID: internalMessageID, driverID: driverID}
	if _, exists := t.pending[key]; exists {
		return nil, fmt.Errorf("消息 %s 在驱动 %s 上已存在未完成的出站跟踪记录", internalMessageID, driverID)
	}

	expiresAt := now.Add(t.ttl)
	record := &PendingOutboundRecord{
		InternalMessageID: internalMessageID,
		RouteKey:          routeKey,
		DriverID:          driverID,
		CreatedAt:         now,
		ExpiresAt:         expiresAt,
		Metadata:          metadata,
	}
	t.pending[key] = record
	heap.Push(&t.pendingExpire, &pendingExpireEntry{expiresAt: expiresAt, key: key})
	return record, nil
}

// FinishTracking 使用最终回执结束一条出站跟踪。
//
// 对应 Python：OutboundTracker.finish_tracking。若此前存在待完成记录，
// 返回该记录；回执带 external_message_id 时会同时写入回执索引。
func (t *OutboundTracker) FinishTracking(receipt DeliveryReceipt) *PendingOutboundRecord {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()

	t.cleanupExpiredLocked(now)

	var pendingRecord *PendingOutboundRecord
	if receipt.DriverID != "" {
		key := pendingKey{internalMessageID: receipt.InternalMessageID, driverID: receipt.DriverID}
		pendingRecord = t.pending[key]
		delete(t.pending, key)
	} else {
		var matchedKeys []pendingKey
		for key, record := range t.pending {
			if record.InternalMessageID == receipt.InternalMessageID {
				matchedKeys = append(matchedKeys, key)
			}
		}
		if len(matchedKeys) == 1 {
			pendingRecord = t.pending[matchedKeys[0]]
			delete(t.pending, matchedKeys[0])
		}
	}

	if receipt.ExternalMessageID != "" {
		expiresAt := now.Add(t.ttl)
		t.receiptsByExt[receipt.ExternalMessageID] = &StoredDeliveryReceipt{
			Receipt:   receipt,
			StoredAt:  now,
			ExpiresAt: expiresAt,
		}
		heap.Push(&t.receiptExpires, &receiptExpireEntry{
			expiresAt:         expiresAt,
			externalMessageID: receipt.ExternalMessageID,
		})
	}
	return pendingRecord
}

// GetPending 根据内部消息 ID 查询待完成记录。
//
// 对应 Python：OutboundTracker.get_pending。driverID 为空时仅在该消息
// 只存在一条待完成记录时返回它。
func (t *OutboundTracker) GetPending(internalMessageID, driverID string) *PendingOutboundRecord {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleanupExpiredLocked(now)

	if driverID != "" {
		return t.pending[pendingKey{internalMessageID: internalMessageID, driverID: driverID}]
	}
	var matched []*PendingOutboundRecord
	for _, record := range t.pending {
		if record.InternalMessageID == internalMessageID {
			matched = append(matched, record)
		}
	}
	if len(matched) == 1 {
		return matched[0]
	}
	return nil
}

// GetReceiptByExternalID 根据外部平台消息 ID 查询已完成回执。
//
// 对应 Python：OutboundTracker.get_receipt_by_external_id。
func (t *OutboundTracker) GetReceiptByExternalID(externalMessageID string) (DeliveryReceipt, bool) {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleanupExpiredLocked(now)
	stored, exists := t.receiptsByExt[externalMessageID]
	if !exists {
		return DeliveryReceipt{}, false
	}
	return stored.Receipt, true
}

// Clear 清空全部待完成记录与已保存回执。
//
// 对应 Python：OutboundTracker.clear。
func (t *OutboundTracker) Clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending = make(map[pendingKey]*PendingOutboundRecord)
	t.pendingExpire = pendingExpireHeap{}
	t.receiptsByExt = make(map[string]*StoredDeliveryReceipt)
	t.receiptExpires = receiptExpireHeap{}
}

// PendingCount 返回当前有效 pending 记录数量（测试/观测用）。
func (t *OutboundTracker) PendingCount() int {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleanupExpiredLocked(now)
	return len(t.pending)
}

// cleanupExpiredLocked 清理内存中已经过期的待完成记录与已保存回执。
//
// 对应 Python：OutboundTracker._cleanup_expired。
func (t *OutboundTracker) cleanupExpiredLocked(now time.Time) {
	t.cleanupExpiredPendingLocked(now)
	t.cleanupExpiredReceiptsLocked(now)
}

// cleanupExpiredPendingLocked 清理已经过期的待完成记录。
//
// 对应 Python：OutboundTracker._cleanup_expired_pending。堆中可能存在
// 已失效的旧节点（提前 finish 后原过期节点仍留在堆里），这里通过
// expiresAt 与当前记录比对跳过旧节点。
func (t *OutboundTracker) cleanupExpiredPendingLocked(now time.Time) {
	for len(t.pendingExpire) > 0 {
		top := t.pendingExpire[0]
		if top.expiresAt.After(now) {
			return
		}
		heap.Pop(&t.pendingExpire)
		record, exists := t.pending[top.key]
		if !exists || !record.ExpiresAt.Equal(top.expiresAt) {
			continue
		}
		delete(t.pending, top.key)
	}
}

// cleanupExpiredReceiptsLocked 清理已经过期的回执索引。
//
// 对应 Python：OutboundTracker._cleanup_expired_receipts。
func (t *OutboundTracker) cleanupExpiredReceiptsLocked(now time.Time) {
	for len(t.receiptExpires) > 0 {
		top := t.receiptExpires[0]
		if top.expiresAt.After(now) {
			return
		}
		heap.Pop(&t.receiptExpires)
		stored, exists := t.receiptsByExt[top.externalMessageID]
		if !exists || !stored.ExpiresAt.Equal(top.expiresAt) {
			continue
		}
		delete(t.receiptsByExt, top.externalMessageID)
	}
}

// pendingExpireEntry 是 pending 过期堆节点。
type pendingExpireEntry struct {
	expiresAt time.Time
	key       pendingKey
}

// pendingExpireHeap 是按过期时间排序的 pending 最小堆。
type pendingExpireHeap []*pendingExpireEntry

func (h pendingExpireHeap) Len() int { return len(h) }
func (h pendingExpireHeap) Less(i, j int) bool {
	if !h[i].expiresAt.Equal(h[j].expiresAt) {
		return h[i].expiresAt.Before(h[j].expiresAt)
	}
	if h[i].key.internalMessageID != h[j].key.internalMessageID {
		return h[i].key.internalMessageID < h[j].key.internalMessageID
	}
	return h[i].key.driverID < h[j].key.driverID
}
func (h pendingExpireHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *pendingExpireHeap) Push(x any)   { *h = append(*h, x.(*pendingExpireEntry)) }
func (h *pendingExpireHeap) Pop() any {
	old := *h
	n := len(old)
	entry := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return entry
}

// receiptExpireEntry 是回执过期堆节点。
type receiptExpireEntry struct {
	expiresAt         time.Time
	externalMessageID string
}

// receiptExpireHeap 是按过期时间排序的回执最小堆。
type receiptExpireHeap []*receiptExpireEntry

func (h receiptExpireHeap) Len() int { return len(h) }
func (h receiptExpireHeap) Less(i, j int) bool {
	if !h[i].expiresAt.Equal(h[j].expiresAt) {
		return h[i].expiresAt.Before(h[j].expiresAt)
	}
	return h[i].externalMessageID < h[j].externalMessageID
}
func (h receiptExpireHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *receiptExpireHeap) Push(x any)   { *h = append(*h, x.(*receiptExpireEntry)) }
func (h *receiptExpireHeap) Pop() any {
	old := *h
	n := len(old)
	entry := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return entry
}
