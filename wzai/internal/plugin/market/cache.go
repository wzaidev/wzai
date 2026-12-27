// Package market 的目录缓存。
//
// 对应 Python 版 src/plugin_market/cache.py：
//   - 跨主循环与 WebUI 线程共享 TTL 缓存；
//   - 合并同一资源的并发请求（single-flight）；
//   - 返回副本，调用方修改不会污染其他消费者。
//
// Go 版额外提供磁盘持久化：索引正文写入 <cacheDir>/<key sha256>.json，
// 并保留 ETag / Last-Modified 以支持条件请求（304 时不再下载正文）。
package market

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Validators 是条件请求使用的缓存校验器。
// 对应 HTTP 的 ETag / Last-Modified 响应头。
type Validators struct {
	ETag         string
	LastModified string
}

// LoaderResult 是缓存加载器的返回值。
type LoaderResult struct {
	// Body 是响应正文；NotModified 为 true 时可以为空。
	Body []byte
	// ETag / LastModified 是响应头中的校验器。
	ETag         string
	LastModified string
	// NotModified 表示上游返回 304，调用方应沿用缓存正文。
	NotModified bool
}

// Loader 加载一份远端资源；prior 为上一次成功请求的校验器（可能为空）。
type Loader func(ctx context.Context, prior Validators) (LoaderResult, error)

// CacheResult 是一次缓存读取结果。
type CacheResult struct {
	// Body 是正文副本。
	Body []byte
	// Hit 表示直接命中 TTL 缓存（没有发起请求）。
	Hit bool
	// NotModified 表示本次向上游发起条件请求并收到 304。
	NotModified bool
	// Shared 表示本次读取复用了其他协程正在进行的加载。
	Shared bool
	// FetchedAt 是正文最后一次成功获取的时间。
	FetchedAt time.Time
	// Remaining 是剩余有效期。
	Remaining time.Duration
}

// cacheRecord 是内存中的一条缓存记录。
type cacheRecord struct {
	ETag         string
	LastModified string
	FetchedAt    time.Time
	Body         []byte
}

// diskRecord 是磁盘缓存的序列化结构。
type diskRecord struct {
	Key          string    `json:"key"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	FetchedAt    time.Time `json:"fetched_at"`
	Body         string    `json:"body"`
}

// inflightCall 表示一次进行中的加载。
type inflightCall struct {
	done chan struct{}
	err  error
}

// Cache 是基于内存 + 磁盘的 TTL 缓存，支持条件请求与并发请求合并。
//
// 对应 Python 版 MarketCache；磁盘持久化让进程重启后仍可发送条件请求，
// 上游返回 304 时无需重新下载索引正文。
type Cache struct {
	dir        string
	maxEntries int

	mu          sync.Mutex
	entries     map[string]*cacheRecord
	inflight    map[string]*inflightCall
	generations map[string]uint64
	now         func() time.Time
}

// NewCache 打开（必要时创建）磁盘缓存目录。
// maxEntries <= 0 时使用默认值 256（与 Python 版 MarketCache 一致）。
func NewCache(dir string, maxEntries int) (*Cache, error) {
	if dir == "" {
		return nil, fmt.Errorf("缓存目录不能为空")
	}
	if maxEntries <= 0 {
		maxEntries = 256
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建插件市场缓存目录失败: %w", err)
	}
	return &Cache{
		dir:         dir,
		maxEntries:  maxEntries,
		entries:     map[string]*cacheRecord{},
		inflight:    map[string]*inflightCall{},
		generations: map[string]uint64{},
		now:         time.Now,
	}, nil
}

// Dir 返回缓存目录。
func (c *Cache) Dir() string { return c.dir }

// SetClock 替换时间源（测试用）。
func (c *Cache) SetClock(fn func() time.Time) {
	if fn == nil {
		fn = time.Now
	}
	c.mu.Lock()
	c.now = fn
	c.mu.Unlock()
}

// Get 读取缓存；TTL 内直接命中，过期或 force 时调用 loader。
// loader 会收到上次成功请求的校验器，从而发送 If-None-Match / If-Modified-Since。
func (c *Cache) Get(ctx context.Context, key string, ttl time.Duration, force bool, loader Loader) (CacheResult, error) {
	if key == "" {
		return CacheResult{}, fmt.Errorf("缓存 key 不能为空")
	}
	if loader == nil {
		return CacheResult{}, fmt.Errorf("缓存加载器不能为空")
	}

	for {
		c.mu.Lock()
		rec := c.entries[key]
		if rec == nil {
			rec = c.loadFromDiskLocked(key)
		}
		now := c.now()
		if !force && rec != nil && ttl > 0 {
			age := now.Sub(rec.FetchedAt)
			if age >= 0 && age < ttl {
				body := cloneBytes(rec.Body)
				fetchedAt := rec.FetchedAt
				c.mu.Unlock()
				return CacheResult{Body: body, Hit: true, FetchedAt: fetchedAt, Remaining: ttl - age}, nil
			}
		}

		// 已有同 key 的在途请求：等待它完成后重新读取缓存。
		if call, ok := c.inflight[key]; ok {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return CacheResult{}, ctx.Err()
			case <-call.done:
			}
			if call.err != nil {
				return CacheResult{}, call.err
			}
			continue
		}

		prior := Validators{}
		if rec != nil {
			prior = Validators{ETag: rec.ETag, LastModified: rec.LastModified}
		}
		call := &inflightCall{done: make(chan struct{})}
		c.inflight[key] = call
		generation := c.generations[key]
		c.mu.Unlock()

		result, err := loader(ctx, prior)

		c.mu.Lock()
		if err != nil {
			if c.inflight[key] == call {
				delete(c.inflight, key)
			}
			call.err = err
			c.mu.Unlock()
			close(call.done)
			return CacheResult{}, err
		}

		var out CacheResult
		unchanged := c.generations[key] == generation
		if result.NotModified {
			// 304：保留原正文，只刷新获取时间与校验器。
			current := c.entries[key]
			if current == nil {
				// 并发失效删除了内存条目时，仍可用本次读取到的旧正文返回。
				current = rec
			}
			if current == nil {
				if c.inflight[key] == call {
					delete(c.inflight, key)
				}
				call.err = fmt.Errorf("缓存未命中却收到 304: %s", key)
				c.mu.Unlock()
				close(call.done)
				return CacheResult{}, call.err
			}
			if result.ETag != "" {
				current.ETag = result.ETag
			}
			if result.LastModified != "" {
				current.LastModified = result.LastModified
			}
			current.FetchedAt = c.now()
			if unchanged {
				c.entries[key] = current
				c.persistLocked(key, current)
			}
			out = CacheResult{
				Body:        cloneBytes(current.Body),
				NotModified: true,
				FetchedAt:   current.FetchedAt,
				Remaining:   ttl,
			}
		} else {
			rec = &cacheRecord{
				ETag:         result.ETag,
				LastModified: result.LastModified,
				FetchedAt:    c.now(),
				Body:         cloneBytes(result.Body),
			}
			// 失效后的旧在途请求不得回填缓存。
			if unchanged {
				c.entries[key] = rec
				c.evictLocked()
				c.persistLocked(key, rec)
			}
			out = CacheResult{
				Body:      cloneBytes(rec.Body),
				FetchedAt: rec.FetchedAt,
				Remaining: ttl,
			}
		}

		if c.inflight[key] == call {
			delete(c.inflight, key)
		}
		c.mu.Unlock()
		close(call.done)
		return out, nil
	}
}

// Invalidate 删除以 prefix 开头的缓存（内存与磁盘）。
// 对应 Python 版 MarketCache.invalidate：旧的在途请求也不能回填失效缓存。
func (c *Cache) Invalidate(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.entries {
		if hasPrefix(key, prefix) {
			delete(c.entries, key)
			_ = os.Remove(c.diskPath(key))
			c.generations[key]++
		}
	}
	for key := range c.inflight {
		if hasPrefix(key, prefix) {
			c.generations[key]++
		}
	}
}

// Len 返回当前内存缓存条目数。
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// diskPath 把缓存 key 映射为磁盘文件路径。
func (c *Cache) diskPath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:])+".json")
}

// loadFromDiskLocked 从磁盘恢复缓存记录；调用方必须持有锁。
func (c *Cache) loadFromDiskLocked(key string) *cacheRecord {
	raw, err := os.ReadFile(c.diskPath(key))
	if err != nil {
		return nil
	}
	var payload diskRecord
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	if payload.Key != key {
		return nil
	}
	rec := &cacheRecord{
		ETag:         payload.ETag,
		LastModified: payload.LastModified,
		FetchedAt:    payload.FetchedAt,
		Body:         []byte(payload.Body),
	}
	c.entries[key] = rec
	return rec
}

// persistLocked 原子写入磁盘缓存；调用方必须持有锁。
func (c *Cache) persistLocked(key string, rec *cacheRecord) {
	payload := diskRecord{
		Key:          key,
		ETag:         rec.ETag,
		LastModified: rec.LastModified,
		FetchedAt:    rec.FetchedAt,
		Body:         string(rec.Body),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if err := writeFileAtomic(c.diskPath(key), data, 0o644); err != nil {
		// 缓存写盘失败不影响本次读取；下次仍会重新请求上游。
		return
	}
}

// evictLocked 在超过上限时淘汰最旧条目；调用方必须持有锁。
func (c *Cache) evictLocked() {
	for len(c.entries) > c.maxEntries {
		var oldestKey string
		var oldest time.Time
		for key, rec := range c.entries {
			if oldestKey == "" || rec.FetchedAt.Before(oldest) {
				oldestKey = key
				oldest = rec.FetchedAt
			}
		}
		if oldestKey == "" {
			return
		}
		delete(c.entries, oldestKey)
		_ = os.Remove(c.diskPath(oldestKey))
	}
}

// cloneBytes 复制字节切片，避免调用方修改缓存正文。
func cloneBytes(in []byte) []byte {
	if in == nil {
		return nil
	}
	out := make([]byte, len(in))
	copy(out, in)
	return out
}

// hasPrefix 是 strings.HasPrefix 的内部别名，避免额外导入。
func hasPrefix(s, prefix string) bool {
	return len(prefix) <= len(s) && s[:len(prefix)] == prefix
}

// writeFileAtomic 先写同目录临时文件再重命名，保证读取方不会看到半截文件。
// 对应 Python 版 sources.save_source_settings 的 mkstemp + os.replace。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("设置文件权限失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("替换文件失败: %w", err)
	}
	return nil
}
