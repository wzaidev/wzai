package contracts

// 工具「**现在能不能调**」的探针契约（对应 Hermes 的 check_fn）。
//
// 它回答的是**可达性**：缺凭据 / 缺二进制 / 后端没连上 / 插件没加载 …
// 既不是「谁有权调」（那是 internal/authz 的事 ✓），
// 也不是「声明合不合法」（那是 `ValidateSpec` 的事 ✓）。
//
// 没有它的话，缺凭据的工具会**带着 schema 出现在 prompt 里**，
// 模型一调就 400 —— 白烧一轮 ✗。

import (
	"context"
	"strings"
	"sync"
	"time"
)

// ToolAvailabilityProbe 是探针的**原始形态**：可返回错误。
//
// 错误表示「**探不出来**」（不是「不可用」）—— 两者要区分 ✓：
// 探不出来时缓存会走**宽限**策略（沿用上次结论）✓。
type ToolAvailabilityProbe interface {
	Available(ctx context.Context, name string) (bool, error)
}

// ToolAvailability 是「现在能不能调」的判定（对应 Hermes 的 check_fn）。
//
// 它回答的是**可达性**：缺凭据 / 缺二进制 / 后端没连上 / 插件没加载 …
// 既不是「谁有权调」（那是 internal/authz 的事 ✓），
// 也不是「声明合不合法」（那是 `ValidateSpec` 的事 ✓）。
//
// 没有它的话，缺凭据的工具会**带着 schema 出现在 prompt 里**，
// 模型一调就 400 —— 白烧一轮 ✗。
type ToolAvailability interface {
	// Available 判断名为 name 的工具当前是否可用。
	Available(ctx context.Context, name string) bool
}

// AvailabilityCache 的默认参数（对应 Hermes `tools/registry.py:258-267`）。
const (
	// DefaultAvailabilityTTL 是探针结论的缓存时长。
	DefaultAvailabilityTTL = 30 * time.Second
	// DefaultAvailabilityGrace 是探针**失败**时的宽限时长：
	// 宽限期内沿用上一次的结论 ✓（别让一次网络抖动把工具从清单里踢掉）。
	DefaultAvailabilityGrace = 60 * time.Second
	// DefaultAvailabilityMaxEntries 是缓存条目上限（超出后淘汰最老的）。
	DefaultAvailabilityMaxEntries = 512
)

// availabilityEntry 是缓存里的一条结论。
type availabilityEntry struct {
	ok       bool
	at       time.Time
	fromFail bool // 上次探针是否失败（决定宽限是否生效）
}

// AvailabilityCache 给探针结果加 TTL 缓存。
//
// 语义（与 Hermes 对齐 ✓）：
//   - 命中且未过 TTL ⇒ 直接用缓存结论 ✓（探针可能很贵，不能每次都问 ✓）；
//   - 未命中或已过 TTL ⇒ 调探针 ✓；
//   - 探针**失败** ⇒ 若存在上次结论且仍在宽限期内 ⇒ **沿用上次结论** ✓
//     （一次抖动不该把工具踢出清单 ✓）；否则按不可用处理 ✓；
//   - 条目数超上限 ⇒ 淘汰**最老**的 ✓；
//   - 可用性属于会话/配置域时，缓存按 `(scope,name)` 分键 ✓，
//     避免一个会话的探针结论污染另一个会话 ✓。
//
// 零值不可用，请用 NewAvailabilityCache。
type AvailabilityCache struct {
	mu    sync.Mutex
	probe ToolAvailabilityProbe

	ttl        time.Duration
	grace      time.Duration
	maxEntries int

	entries map[string]availabilityEntry
	// order 记录插入顺序，用于淘汰最老的条目。
	order []string
}

// NewAvailabilityCache 创建缓存。
func NewAvailabilityCache(probe ToolAvailabilityProbe) *AvailabilityCache {
	return &AvailabilityCache{
		probe:      probe,
		ttl:        DefaultAvailabilityTTL,
		grace:      DefaultAvailabilityGrace,
		maxEntries: DefaultAvailabilityMaxEntries,
		entries:    map[string]availabilityEntry{},
	}
}

// SetTTL 覆盖缓存时长（<=0 时用默认值）。
func (c *AvailabilityCache) SetTTL(ttl time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if ttl > 0 {
		c.ttl = ttl
	} else {
		c.ttl = DefaultAvailabilityTTL
	}
	c.mu.Unlock()
}

// availabilityScopeKey 是 ctx 里的可用性作用域键。
type availabilityScopeKey struct{}

// WithAvailabilityScope 给探针调用绑定可用性作用域。
//
// 探针可能读取会话/租户/配置绑定的凭据或后端状态；同一工具名在不同 scope
// 下的结论不同。scope 为空表示无作用域（等价全局键）。
func WithAvailabilityScope(ctx context.Context, scope string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, availabilityScopeKey{}, strings.TrimSpace(scope))
}

// AvailabilityScopeFromContext 读取探针作用域；未设置时返回空串。
func AvailabilityScopeFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	scope, _ := ctx.Value(availabilityScopeKey{}).(string)
	return strings.TrimSpace(scope)
}

// availabilityCacheKey 构造缓存键；scope 与 name 都不能以分隔符混淆键边界。
func availabilityCacheKey(scope, name string) string {
	return scope + "\x00" + name
}

// Available 返回工具当前是否可用（带缓存）。
func (c *AvailabilityCache) Available(ctx context.Context, name string) bool {
	if c == nil || c.probe == nil {
		return true
	}
	now := time.Now()
	scope := AvailabilityScopeFromContext(ctx)
	key := availabilityCacheKey(scope, name)

	c.mu.Lock()
	entry, cached := c.entries[key]
	ttl := c.ttl
	grace := c.grace
	if cached && !entry.fromFail && now.Sub(entry.at) < ttl {
		c.mu.Unlock()
		return entry.ok
	}
	c.mu.Unlock()

	ok, err := c.probe.Available(ctx, name)

	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		// 探针失败：宽限期内沿用上次结论 ✓，否则按不可用 ✓。
		if cached && now.Sub(entry.at) < grace {
			return entry.ok
		}
		c.storeLocked(key, availabilityEntry{ok: false, at: now, fromFail: true})
		return false
	}
	c.storeLocked(key, availabilityEntry{ok: ok, at: now})
	return ok
}

// storeLocked 写入一条结论并维护条目上限（调用方必须持锁）。
func (c *AvailabilityCache) storeLocked(key string, entry availabilityEntry) {
	if _, exists := c.entries[key]; !exists {
		c.order = append(c.order, key)
	}
	c.entries[key] = entry
	for len(c.order) > c.maxEntries {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

// Invalidate 让某个工具在**所有作用域**的缓存失效（下次重新探）。
//
// 可用性状态可能因全局后端/凭据变化而失效；只清当前 scope 会留下别的
// scope 的陈旧结论。遍历键数上限受 maxEntries 约束，代价有界。
func (c *AvailabilityCache) Invalidate(name string) {
	if c == nil {
		return
	}
	suffix := "\x00" + name
	c.mu.Lock()
	delete(c.entries, name)
	for i := 0; i < len(c.order); {
		key := c.order[i]
		if key == name || strings.HasSuffix(key, suffix) {
			delete(c.entries, key)
			c.order = append(c.order[:i], c.order[i+1:]...)
			continue
		}
		i++
	}
	c.mu.Unlock()
}

// InvalidateScope 让某个作用域的全部工具缓存失效。
func (c *AvailabilityCache) InvalidateScope(scope string) {
	if c == nil {
		return
	}
	scope = strings.TrimSpace(scope)
	prefix := scope + "\x00"
	c.mu.Lock()
	for i := 0; i < len(c.order); {
		key := c.order[i]
		if key == prefix || strings.HasPrefix(key, prefix) {
			delete(c.entries, key)
			c.order = append(c.order[:i], c.order[i+1:]...)
			continue
		}
		i++
	}
	c.mu.Unlock()
}
