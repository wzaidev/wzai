package retry

// 分段正文的**进程内暂存**。
//
// 为什么需要它：续传（只重发剩下几段）需要**每段的正文**，
// 但正文**绝对不能**进 `contracts.DeliveryOutcome` ——
// 那个结构会被 JSON 序列化、进日志、进回执库 ⇒ 泄正文。
//
// 所以分工是：
//
//   - `contracts.DeliveryOutcome` 只带 **SegmentRef{序号, 标识, 长度}**
//     + 一个不透明的 `ResumeToken`（几十字节）；
//   - **正文只存在本文件的 SegmentStaging 里**（一个进程内的 map）。
//
// ⇒ 日志、JSON、回执里出现的只有「第几段 / 多长 / 一个随机串」，
// **正文永远不落日志** ✓。
//
// 暂存的边界（都是有界的，不是内存黑洞）：
//
//   - TTL：正文过期即丢弃（续传时取不到 ⇒ 不可续传 ⇒ fail closed ✓）；
//   - 条数上限：超出即淘汰最老的（宁可续传失败，也不要无限占内存）；
//   - 单条长度上限：超长正文直接**拒绝暂存**（⇒ 不可续传）。
//
// 并发安全。

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/contracts"
)

// 暂存的错误。
var (
	// ErrStagingFull 表示暂存已达条数上限（正文无处安放 ⇒ 不可续传）。
	ErrStagingFull = errors.New("分段正文暂存已满")
	// ErrSegmentTooLong 表示单段正文超过长度上限（拒绝暂存 ⇒ 不可续传）。
	ErrSegmentTooLong = errors.New("分段正文超过长度上限")
	// ErrStagingNotFound 表示 token 不存在或已过期（⇒ 不可续传，fail closed）。
	ErrStagingNotFound = errors.New("分段正文暂存不存在或已过期")
)

// 暂存的默认参数。
const (
	// DefaultStagingTTL 是正文在暂存里的存活时间。
	//
	// 取值理由：续传只发生在**紧接着**的那次重试窗口里（退避通常在秒级），
	// 所以分钟级的 TTL 足够；再长就只是白占内存。
	DefaultStagingTTL = 10 * time.Minute
	// DefaultStagingMaxEntries 是暂存的最大条数。
	DefaultStagingMaxEntries = 1024
	// DefaultStagingMaxSegmentBytes 是单段正文的字节上限。
	DefaultStagingMaxSegmentBytes = 64 * 1024
)

// stagedSegment 是一条暂存的分段正文。
type stagedSegment struct {
	// bodies 是这一组各段的正文（**只存在这里**，顺序即段序）。
	//
	// 用切片而不是拼接字符串：正文中出现任意字节都不会破坏段的边界。
	bodies []string
	// refs 是各段的引用信息（不含正文）。
	refs []contracts.SegmentRef
	// expiresAt 是过期时刻。
	expiresAt time.Time
	// storedAt 是写入时刻（淘汰最老时用）。
	storedAt time.Time
}

// SegmentStaging 是分段正文的进程内暂存。
//
// 正文只活在这里 —— 不进 outcome、不进日志、不进 JSON ✓。
type SegmentStaging struct {
	mu sync.Mutex
	// items 是 token → 暂存项。
	items map[string]*stagedSegment
	// order 是 token 的先进先出顺序（淘汰最老时用）。
	order []string
	// ttl 是正文存活时间。
	ttl time.Duration
	// maxEntries 是最大条数。
	maxEntries int
	// maxSegmentBytes 是单段正文字节上限。
	maxSegmentBytes int
	// now 是取当前时刻的函数（测试可注入 ⇒ 不必 sleep 就能测过期）。
	now func() time.Time
	// newToken 是生成 token 的函数（测试可注入）。
	newToken func() (string, error)
}

// NewSegmentStaging 创建暂存。
//
// 参数 <= 0 时取默认值。
func NewSegmentStaging(ttl time.Duration, maxEntries, maxSegmentBytes int) *SegmentStaging {
	if ttl <= 0 {
		ttl = DefaultStagingTTL
	}
	if maxEntries <= 0 {
		maxEntries = DefaultStagingMaxEntries
	}
	if maxSegmentBytes <= 0 {
		maxSegmentBytes = DefaultStagingMaxSegmentBytes
	}
	return &SegmentStaging{
		items:           make(map[string]*stagedSegment),
		ttl:             ttl,
		maxEntries:      maxEntries,
		maxSegmentBytes: maxSegmentBytes,
		now:             time.Now,
		newToken:        randomToken,
	}
}

// defaultSegmentStaging 是进程级默认暂存（单例）。
var defaultSegmentStaging = NewSegmentStaging(DefaultStagingTTL, DefaultStagingMaxEntries, DefaultStagingMaxSegmentBytes)

// DefaultSegmentStaging 返回进程级默认暂存。
func DefaultSegmentStaging() *SegmentStaging { return defaultSegmentStaging }

// randomToken 生成一个不透明的随机 token。
func randomToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// Put 把一组分段正文暂存起来，返回 token 与各段的引用。
//
// bodies 是各段的正文（顺序即段序）。
//
// 返回的引用**只有序号/标识/长度** —— 没有正文 ✓。
//
// 失败情形（都不静默）：正文超长 ⇒ ErrSegmentTooLong；暂存已满 ⇒ ErrStagingFull。
func (s *SegmentStaging) Put(bodies []string) (string, []contracts.SegmentRef, error) {
	if s == nil {
		return "", nil, ErrStagingNotFound
	}
	if len(bodies) == 0 {
		return "", nil, ErrStagingNotFound
	}
	// 先全部校验长度：有一段超长就**整组不放**（半截暂存更难收拾）。
	refs := make([]contracts.SegmentRef, 0, len(bodies))
	for i, body := range bodies {
		if len(body) > s.maxSegmentBytes {
			return "", nil, ErrSegmentTooLong
		}
		refs = append(refs, contracts.SegmentRef{
			Index:  i,
			ID:     segmentID(i, len(body)),
			Length: len(body),
		})
	}

	token, err := s.newToken()
	if err != nil {
		return "", nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupExpiredLocked(s.now())

	// 满了 ⇒ 淘汰最老的，直到有空位（腾不出 ⇒ ErrStagingFull）。
	for len(s.items) >= s.maxEntries {
		if !s.evictOldestLocked() {
			return "", nil, ErrStagingFull
		}
	}

	now := s.now()
	s.items[token] = &stagedSegment{
		bodies:    append([]string(nil), bodies...),
		refs:      append([]contracts.SegmentRef(nil), refs...),
		expiresAt: now.Add(s.ttl),
		storedAt:  now,
	}
	s.order = append(s.order, token)
	return token, refs, nil
}

// Get 取回暂存的正文与引用。
//
// token 不存在或已过期 ⇒ ErrStagingNotFound（⇒ 不可续传，fail closed ✓）。
func (s *SegmentStaging) Get(token string) ([]string, []contracts.SegmentRef, error) {
	if s == nil || token == "" {
		return nil, nil, ErrStagingNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupExpiredLocked(s.now())

	item, ok := s.items[token]
	if !ok {
		return nil, nil, ErrStagingNotFound
	}
	// 拷贝一份出去：调用方拿到的是**快照**，改不到暂存里的原文。
	return append([]string(nil), item.bodies...), append([]contracts.SegmentRef(nil), item.refs...), nil
}

// Drop 丢弃一个 token 的暂存（续传成功后调用，回收内存）。
func (s *SegmentStaging) Drop(token string) {
	if s == nil || token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, token)
	for i, t := range s.order {
		if t == token {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// Len 返回当前暂存的条数（测试用）。
func (s *SegmentStaging) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupExpiredLocked(s.now())
	return len(s.items)
}

// cleanupExpiredLocked 清掉过期项（调用方必须已持有锁）。
func (s *SegmentStaging) cleanupExpiredLocked(now time.Time) {
	if s.items == nil {
		return
	}
	for token, item := range s.items {
		if now.After(item.expiresAt) {
			delete(s.items, token)
		}
	}
	// 同步清理 order（保留仍在 items 里的 token）。
	kept := s.order[:0]
	for _, token := range s.order {
		if _, ok := s.items[token]; ok {
			kept = append(kept, token)
		}
	}
	s.order = kept
}

// evictOldestLocked 淘汰最老的一条（调用方必须已持有锁）。
func (s *SegmentStaging) evictOldestLocked() bool {
	for len(s.order) > 0 {
		oldest := s.order[0]
		s.order = s.order[1:]
		if _, ok := s.items[oldest]; ok {
			delete(s.items, oldest)
			return true
		}
	}
	// order 空了但 items 还有 ⇒ 兜底扫一遍。
	for token := range s.items {
		delete(s.items, token)
		return true
	}
	return false
}

// segmentID 生成一段的标识（**不含正文**）。
func segmentID(index, length int) string {
	return "seg-" + strconv.Itoa(index) + "-" + strconv.Itoa(length)
}
