package webui

import (
	"sync"
	"time"
)

// CacheEntry is one cached item with TTL.
type CacheEntry struct {
	Value   any
	Expires time.Time // zero = no expiry
}

// CacheManager is a small in-memory TTL cache shared by plugins via the
// webui service (framework-level cache layer).
type CacheManager struct {
	mu      sync.RWMutex
	items   map[string]CacheEntry
	hits    int64
	misses  int64
	sets    int64
	evicted int64
	stopCh  chan struct{}
	// closeOnce 让 Close **可重复调用** ——
	// 关停路径可能有多个来源（监听器停止钩子 + 服务停止钩子），
	// 重复 close 同一个 channel 会 panic（close of closed channel）。
	closeOnce sync.Once
}

func NewCacheManager() *CacheManager {
	c := &CacheManager{items: map[string]CacheEntry{}, stopCh: make(chan struct{})}
	go c.gcLoop()
	return c
}

// Close stops the GC loop. It is safe to call multiple times.
func (c *CacheManager) Close() { c.closeOnce.Do(func() { close(c.stopCh) }) }

func (c *CacheManager) gcLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case now := <-t.C:
			c.mu.Lock()
			for k, e := range c.items {
				if !e.Expires.IsZero() && now.After(e.Expires) {
					delete(c.items, k)
					c.evicted++
				}
			}
			c.mu.Unlock()
		}
	}
}

// Set stores a value; ttl <= 0 means no expiry.
func (c *CacheManager) Set(key string, value any, ttl time.Duration) {
	e := CacheEntry{Value: value}
	if ttl > 0 {
		e.Expires = time.Now().Add(ttl)
	}
	c.mu.Lock()
	c.items[key] = e
	c.sets++
	c.mu.Unlock()
}

// Get fetches a value; reports (value, found).
func (c *CacheManager) Get(key string) (any, bool) {
	c.mu.RLock()
	e, ok := c.items[key]
	c.mu.RUnlock()
	if !ok {
		c.mu.Lock()
		c.misses++
		c.mu.Unlock()
		return nil, false
	}
	if !e.Expires.IsZero() && time.Now().After(e.Expires) {
		c.mu.Lock()
		delete(c.items, key)
		c.evicted++
		c.misses++
		c.mu.Unlock()
		return nil, false
	}
	c.mu.Lock()
	c.hits++
	c.mu.Unlock()
	return e.Value, true
}

// Keys returns all live cache keys.
func (c *CacheManager) Keys() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := time.Now()
	out := make([]string, 0, len(c.items))
	for k, e := range c.items {
		if !e.Expires.IsZero() && now.After(e.Expires) {
			continue
		}
		out = append(out, k)
	}
	return out
}

// GetDetailed returns the value plus metadata.
func (c *CacheManager) GetDetailed(key string) (any, time.Time, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.items[key]
	if !ok {
		return nil, time.Time{}, false
	}
	if !e.Expires.IsZero() && time.Now().After(e.Expires) {
		return nil, time.Time{}, false
	}
	return e.Value, e.Expires, true
}

// Delete removes a key.
func (c *CacheManager) Delete(key string) {
	c.mu.Lock()
	delete(c.items, key)
	c.mu.Unlock()
}

// Clear flushes every entry, returning how many were removed.
func (c *CacheManager) Clear() int {
	c.mu.Lock()
	n := len(c.items)
	c.items = map[string]CacheEntry{}
	c.mu.Unlock()
	return n
}

// Stats returns cache statistics.
func (c *CacheManager) Stats() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return map[string]any{
		"items":   len(c.items),
		"hits":    c.hits,
		"misses":  c.misses,
		"sets":    c.sets,
		"evicted": c.evicted,
	}
}
