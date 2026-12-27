package platformio

import (
	"container/heap"
	"fmt"
	"sync"
	"time"
)

// MessageDeduplicator 使用基于 TTL 的内存缓存进行入站消息去重。
//
// 对应 Python：dedupe.py 的 MessageDeduplicator。
//
// 主要用于解决同一条外部消息被重复送入 Core 的问题，例如双路径并存、
// 适配器重试、重连或重复回调等场景。Broker 可以借助这个组件在进入 Core
// 前先拦住重复投递，避免重复处理、重复回复和重复入库。
//
// 实现基于 “map + 最小堆“：map 负责 O(1) 级别的去重键查找，堆负责按
// 过期时间顺序做懒清理。
type MessageDeduplicator struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	expireHeap expireHeap
	seen       map[string]time.Time
	now        func() time.Time // 单调时钟注入点，测试用
}

// NewMessageDeduplicator 初始化去重器。
//
// 对应 Python：MessageDeduplicator.__init__。ttlSeconds <= 0 或
// maxEntries <= 0 时报错（Python 抛 ValueError）。
func NewMessageDeduplicator(ttl time.Duration, maxEntries int) (*MessageDeduplicator, error) {
	if ttl <= 0 {
		return nil, fmt.Errorf("ttl_seconds 必须大于 0")
	}
	if maxEntries <= 0 {
		return nil, fmt.Errorf("max_entries 必须大于 0")
	}
	return &MessageDeduplicator{
		ttl:        ttl,
		maxEntries: maxEntries,
		expireHeap: expireHeap{},
		seen:       make(map[string]time.Time),
		now:        time.Now,
	}, nil
}

// MarkSeen 标记一条去重键已经出现过。
//
// 对应 Python：MessageDeduplicator.mark_seen。若该键在当前 TTL 窗口内
// 首次出现则返回 true，否则返回 false。
//
// 方法会先基于最小堆做一次懒清理，再判断当前键是否仍在有效期内；
// 缓存达到上限时会优先淘汰“最早过期的仍然有效的键”。
func (d *MessageDeduplicator) MarkSeen(dedupeKey string) bool {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()

	d.purgeExpiredLocked(now)

	if expiresAt, exists := d.seen[dedupeKey]; exists && expiresAt.After(now) {
		return false
	}

	if len(d.seen) >= d.maxEntries {
		d.evictEarliestLiveLocked()
	}

	expiresAt := now.Add(d.ttl)
	d.seen[dedupeKey] = expiresAt
	heap.Push(&d.expireHeap, &expireEntry{expiresAt: expiresAt, key: dedupeKey})
	return true
}

// Seen 返回某条去重键当前是否仍处于 TTL 窗口内。
func (d *MessageDeduplicator) Seen(dedupeKey string) bool {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.purgeExpiredLocked(now)
	expiresAt, exists := d.seen[dedupeKey]
	return exists && expiresAt.After(now)
}

// Len 返回当前缓存中的有效去重键数量。
func (d *MessageDeduplicator) Len() int {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.purgeExpiredLocked(now)
	return len(d.seen)
}

// Clear 清空全部去重缓存。
//
// 对应 Python：MessageDeduplicator.clear。
func (d *MessageDeduplicator) Clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expireHeap = expireHeap{}
	d.seen = make(map[string]time.Time)
}

// purgeExpiredLocked 从缓存中清理已经过期的去重键。
//
// 对应 Python：MessageDeduplicator._purge_expired。堆中可能存在旧版本
// 节点（同一个键被重新写入后旧过期时间节点仍留在堆里），这里通过与
// map 中当前值比对跳过失效节点。
func (d *MessageDeduplicator) purgeExpiredLocked(now time.Time) {
	for len(d.expireHeap) > 0 {
		top := d.expireHeap[0]
		if top.expiresAt.After(now) {
			return
		}
		heap.Pop(&d.expireHeap)
		if currentExpiresAt, exists := d.seen[top.key]; !exists || !currentExpiresAt.Equal(top.expiresAt) {
			continue
		}
		delete(d.seen, top.key)
	}
}

// evictEarliestLiveLocked 当缓存达到容量上限时，淘汰一条最早过期的有效键。
//
// 对应 Python：MessageDeduplicator._evict_earliest_live。
func (d *MessageDeduplicator) evictEarliestLiveLocked() {
	for len(d.expireHeap) > 0 {
		entry := heap.Pop(&d.expireHeap).(*expireEntry)
		currentExpiresAt, exists := d.seen[entry.key]
		if !exists || !currentExpiresAt.Equal(entry.expiresAt) {
			continue
		}
		delete(d.seen, entry.key)
		return
	}
}

// expireEntry 是过期堆中的节点。
type expireEntry struct {
	expiresAt time.Time
	key       string
}

// expireHeap 是按过期时间排序的最小堆。
type expireHeap []*expireEntry

func (h expireHeap) Len() int { return len(h) }
func (h expireHeap) Less(i, j int) bool {
	if !h[i].expiresAt.Equal(h[j].expiresAt) {
		return h[i].expiresAt.Before(h[j].expiresAt)
	}
	// 时间戳相同时按键名排序，保证堆行为确定。
	return h[i].key < h[j].key
}
func (h expireHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *expireHeap) Push(x any)   { *h = append(*h, x.(*expireEntry)) }
func (h *expireHeap) Pop() any {
	old := *h
	n := len(old)
	entry := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return entry
}
