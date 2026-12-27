// lru.go 实现内置 provider 的 LRU 结果缓存。
//
// Prefetch 的"必须快"契约靠它兑现：缓存命中走纯内存路径（互斥锁 + map），
// 永不等待 kernel 检索。容量固定，淘汰最久未访问的条目。
package provider

import (
	"container/list"
	"sync"
)

// lruEntry 是缓存条目。
type lruEntry struct {
	key   string
	value string
}

// lruCache 是固定容量的 LRU 缓存，读写安全。
type lruCache struct {
	mu       sync.Mutex
	capacity int
	// ll 的 front 是最近访问，back 是最久未访问。
	ll    *list.List
	items map[string]*list.Element
}

// newLRUCache 创建缓存；capacity<=0 时按 1 处理。
func newLRUCache(capacity int) *lruCache {
	if capacity <= 0 {
		capacity = 1
	}
	return &lruCache{
		capacity: capacity,
		ll:       list.New(),
		items:    make(map[string]*list.Element, capacity),
	}
}

// Get 返回缓存值；命中时把条目移到最前。
func (c *lruCache) Get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return "", false
	}
	c.ll.MoveToFront(elem)
	return elem.Value.(*lruEntry).value, true
}

// Put 写入缓存；超出容量时淘汰最久未访问条目。
func (c *lruCache) Put(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.ll.MoveToFront(elem)
		elem.Value.(*lruEntry).value = value
		return
	}
	c.items[key] = c.ll.PushFront(&lruEntry{key: key, value: value})
	for c.ll.Len() > c.capacity {
		oldest := c.ll.Back()
		if oldest == nil {
			return
		}
		c.ll.Remove(oldest)
		delete(c.items, oldest.Value.(*lruEntry).key)
	}
}

// Len 返回当前条目数。
func (c *lruCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

// Purge 清空缓存。
func (c *lruCache) Purge() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.items = make(map[string]*list.Element, c.capacity)
}
