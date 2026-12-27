package contracts

// 本文件钉住「可用性探针的缓存语义」。
//
// 对应 Hermes `tools/registry.py:258-267`：TTL 30s、失败宽限 60s、缓存上限 512 ✓。
//
// 为什么需要缓存：探针可能**很贵**（要探测后端连通性、读凭据文件 …），
// 每轮构建工具清单都问一遍 ⇒ 主链路被拖死 ✗。
// 为什么需要**失败宽限**：一次网络抖动不该把工具从清单里踢掉
// ⇒ 探针失败时在宽限期内**沿用上一次的结论** ✓。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// fakeProbe 是可控的探针桩。
type fakeProbe struct {
	mu sync.Mutex
	// ok 是探针的返回值。
	ok bool
	// err 非 nil 时探针「探不出来」（不是「不可用」）。
	err error
	// calls 记录被调用的次数。
	calls int
}

func (f *fakeProbe) Available(_ context.Context, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.ok, f.err
}

func (f *fakeProbe) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeProbe) set(ok bool, err error) {
	f.mu.Lock()
	f.ok = ok
	f.err = err
	f.mu.Unlock()
}

// TestAvailabilityCacheCachesProbeResults 验证：
// 探针结果被缓存（TTL 内不再调用探针），TTL 过期后重新探。
func TestAvailabilityCacheCachesProbeResults(t *testing.T) {
	probe := &fakeProbe{ok: true}
	cache := NewAvailabilityCache(probe)
	cache.SetTTL(50 * time.Millisecond)

	assert.True(t, cache.Available(context.Background(), "alpha"), "探针通过时应当可用")
	assert.Equal(t, 1, probe.callCount(), "第一次应当真的调用探针")

	// TTL 内 ⇒ 直接用缓存，不再调探针 ✓。
	assert.True(t, cache.Available(context.Background(), "alpha"))
	assert.Equal(t, 1, probe.callCount(), "TTL 内不应重复调用探针")

	// 换成不可用，但缓存还没过期 ⇒ 仍然用旧结论 ✓（这正是缓存的意义 ✓）。
	probe.set(false, nil)
	assert.True(t, cache.Available(context.Background(), "alpha"),
		"TTL 内应当沿用缓存结论，不受探针变化影响")
	assert.Equal(t, 1, probe.callCount())

	// TTL 过期 ⇒ 重新探 ⇒ 拿到新结论 ✓。
	time.Sleep(80 * time.Millisecond)
	assert.False(t, cache.Available(context.Background(), "alpha"), "TTL 过期后应当重新探并采用新结论")
	assert.Equal(t, 2, probe.callCount(), "TTL 过期后应当重新调用探针")
}

// TestAvailabilityCacheUsesGracePeriodOnProbeFailure 验证：
// 探针**失败**时，宽限期内沿用上次结论；没有上次结论则按不可用处理。
func TestAvailabilityCacheUsesGracePeriodOnProbeFailure(t *testing.T) {
	probe := &fakeProbe{ok: true}
	cache := NewAvailabilityCache(probe)
	cache.SetTTL(10 * time.Millisecond)

	// 先拿一个「可用」的结论 ✓。
	assert.True(t, cache.Available(context.Background(), "alpha"))

	// 探针开始失败 ⇒ 宽限期内沿用「可用」✓（一次抖动不该把工具踢掉 ✓）。
	probe.set(false, errors.New("后端暂时连不上"))
	time.Sleep(20 * time.Millisecond) // 过了 TTL ⇒ 会真的去探 ⇒ 探失败
	assert.True(t, cache.Available(context.Background(), "alpha"),
		"探针失败且仍在宽限期内时，应当沿用上一次的结论")

	// 没有任何历史结论时 ⇒ 探针失败 ⇒ 不可用 ✓。
	fresh := NewAvailabilityCache(&fakeProbe{ok: false, err: errors.New("连不上")})
	assert.False(t, fresh.Available(context.Background(), "beta"),
		"没有历史结论且探针失败时，应当按不可用处理")

	// 条目上限：超出后淘汰最老的 ✓。
	capped := NewAvailabilityCache(&fakeProbe{ok: true})
	capped.maxEntries = 2
	capped.Available(context.Background(), "a")
	capped.Available(context.Background(), "b")
	capped.Available(context.Background(), "c")
	assert.Len(t, capped.entries, 2, "缓存条目数不应超过上限")
	_, stillThere := capped.entries["a"]
	assert.False(t, stillThere, "最老的条目应当被淘汰")
}

// scopedProbe 记录每次探针调用时的作用域，用于验证缓存分键。
type scopedProbe struct {
	mu    sync.Mutex
	ok    bool
	err   error
	calls []string
}

func (p *scopedProbe) Available(ctx context.Context, _ string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, AvailabilityScopeFromContext(ctx))
	return p.ok, p.err
}

func (p *scopedProbe) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *scopedProbe) scopes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

// TestAvailabilityCacheKeysResultsByScope 验证会话/配置域探针不跨作用域污染。
func TestAvailabilityCacheKeysResultsByScope(t *testing.T) {
	probe := &scopedProbe{ok: true}
	cache := NewAvailabilityCache(probe)
	cache.SetTTL(time.Hour)

	scopeA := context.Background()
	scopeB := WithAvailabilityScope(context.Background(), "session-b")
	scopeA = WithAvailabilityScope(scopeA, "session-a")

	assert.True(t, cache.Available(scopeA, "tool"))
	assert.Equal(t, []string{"session-a"}, probe.scopes())

	// 同 scope TTL 内命中；不同 scope 必须重新探，不能沿用 A 的结论。
	assert.True(t, cache.Available(scopeA, "tool"))
	assert.Equal(t, 1, probe.callCount())
	assert.Len(t, cache.entries, 1)

	probe.ok = false
	assert.False(t, cache.Available(scopeB, "tool"), "scope B 不得复用 scope A 的可用结论")
	assert.Equal(t, []string{"session-a", "session-b"}, probe.scopes())
	assert.Len(t, cache.entries, 2)

	// B 已缓存 false；同 scope 命中，A 仍保留自己的 true。
	probe.ok = true
	assert.False(t, cache.Available(scopeB, "tool"))
	assert.True(t, cache.Available(scopeA, "tool"))
	assert.Equal(t, 2, probe.callCount())
}

// TestAvailabilityCacheInvalidateCoversAllScopes 验证全局失效与作用域失效。
func TestAvailabilityCacheInvalidateCoversAllScopes(t *testing.T) {
	probe := &scopedProbe{ok: true}
	cache := NewAvailabilityCache(probe)
	cache.SetTTL(time.Hour)

	ctxA := WithAvailabilityScope(context.Background(), "a")
	ctxB := WithAvailabilityScope(context.Background(), "b")
	assert.True(t, cache.Available(ctxA, "tool"))
	assert.True(t, cache.Available(ctxB, "tool"))
	assert.Len(t, cache.entries, 2)

	cache.Invalidate("tool")
	assert.Empty(t, cache.entries, "全局失效必须清除所有 scope 的同名工具")

	cache.InvalidateScope("a")
	assert.Empty(t, cache.entries, "空缓存上的 scope 失效应安全")
}
