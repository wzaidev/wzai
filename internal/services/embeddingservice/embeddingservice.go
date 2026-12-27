// Package embeddingservice 提供文本嵌入服务，带内存缓存。
//
// 对应 Python 版 src/services/embedding_service.py：
//   - EmbeddingServiceClient 是嵌入服务门面
//   - 调用 internal/llm.Manager.Embed 生成向量
//   - 带 LRU 缓存避免重复嵌入相同文本
package embeddingservice

import (
	"context"
	"fmt"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/llm"
)

// 日志器。
var log = logger.Get("embedding_service")

// EmbeddingResult 是一次嵌入的结果。
type EmbeddingResult struct {
	Embedding []float32
	Model     string
	Provider  string
}

// Client 是嵌入服务客户端，对应 Python 版 EmbeddingServiceClient。
type Client struct {
	manager *llm.Manager
	cache   *lruCache
}

// NewClient 创建嵌入客户端。
func NewClient(manager *llm.Manager, cacheSize int) *Client {
	if cacheSize <= 0 {
		cacheSize = 512
	}
	return &Client{manager: manager, cache: newLRU(cacheSize)}
}

// EmbedText 生成单条文本的嵌入向量，对应 Python 版 embed_text。
func (c *Client) EmbedText(ctx context.Context, text string) (*EmbeddingResult, error) {
	if text == "" {
		return nil, fmt.Errorf("嵌入输入不能为空")
	}
	// 命中缓存。
	if vec, ok := c.cache.get(text); ok {
		return &EmbeddingResult{Embedding: vec}, nil
	}
	vecs, err := c.manager.Embed([]string{text})
	if err != nil {
		return nil, fmt.Errorf("嵌入失败: %w", err)
	}
	if len(vecs) == 0 {
		return nil, fmt.Errorf("嵌入返回空结果")
	}
	c.cache.put(text, vecs[0])
	return &EmbeddingResult{Embedding: vecs[0]}, nil
}

// EmbedTexts 批量生成文本嵌入向量，对应 Python 版 embed_texts。
func (c *Client) EmbedTexts(ctx context.Context, texts []string) ([]*EmbeddingResult, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	// 区分已缓存与未缓存。
	results := make([]*EmbeddingResult, len(texts))
	var pending []int
	var pendingTexts []string
	for i, text := range texts {
		if vec, ok := c.cache.get(text); ok {
			results[i] = &EmbeddingResult{Embedding: vec}
			continue
		}
		pending = append(pending, i)
		pendingTexts = append(pendingTexts, text)
	}
	if len(pendingTexts) == 0 {
		return results, nil
	}
	vecs, err := c.manager.Embed(pendingTexts)
	if err != nil {
		return nil, fmt.Errorf("批量嵌入失败: %w", err)
	}
	// 向量数必须与待处理文本数一致。
	// 少一条时下面按 pending[i] 取值会**下标越界 panic**，
	// 而 goroutine 里的 panic 会直接终止整个进程 ——
	// 所以这里明确报错，而不是让它崩。
	if len(vecs) != len(pending) {
		return nil, fmt.Errorf("批量嵌入结果数量不匹配：期望 %d 条，实际 %d 条", len(pending), len(vecs))
	}
	for i, vec := range vecs {
		idx := pending[i]
		results[idx] = &EmbeddingResult{Embedding: vec}
		c.cache.put(pendingTexts[i], vec)
	}
	return results, nil
}

// lruCache 是简单的 LRU 缓存。
type lruCache struct {
	mu       sync.Mutex
	capacity int
	items    map[string]*cacheEntry
	head     *cacheEntry
	tail     *cacheEntry
}

type cacheEntry struct {
	key  string
	val  []float32
	prev *cacheEntry
	next *cacheEntry
}

// newLRU 创建 LRU 缓存。
func newLRU(capacity int) *lruCache {
	c := &lruCache{capacity: capacity, items: map[string]*cacheEntry{}}
	c.head = &cacheEntry{}
	c.tail = &cacheEntry{}
	c.head.next = c.tail
	c.tail.prev = c.head
	return c
}

// get 从缓存获取。
func (c *lruCache) get(key string) ([]float32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.moveToFront(e)
	return e.val, true
}

// put 写入缓存。
func (c *lruCache) put(key string, val []float32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		e.val = val
		c.moveToFront(e)
		return
	}
	e := &cacheEntry{key: key, val: val}
	c.items[key] = e
	c.addToFront(e)
	if len(c.items) > c.capacity {
		oldest := c.tail.prev
		if oldest != c.head {
			c.remove(oldest)
			delete(c.items, oldest.key)
		}
	}
}

// moveToFront 把节点移到头部。
func (c *lruCache) moveToFront(e *cacheEntry) {
	c.remove(e)
	c.addToFront(e)
}

// addToFront 在头部添加节点。
func (c *lruCache) addToFront(e *cacheEntry) {
	e.prev = c.head
	e.next = c.head.next
	c.head.next.prev = e
	c.head.next = e
}

// remove 移除节点。
func (c *lruCache) remove(e *cacheEntry) {
	e.prev.next = e.next
	e.next.prev = e.prev
}
