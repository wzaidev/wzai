package memoryinject

// 本文件验证注入器的 provider 快路径扩展：
//   - provider 返回非空时直接采用（不走 MemorySearcher）；
//   - provider 未命中时回退到既有启发式路径；
//   - 未命中同时为下一轮预热（QueuePrefetch 被调用）。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProvider 是 MemoryProvider 假件。
type fakeProvider struct {
	mu        sync.Mutex
	block     string // Prefetch 返回的块
	err       error
	queued    []string
	prefetchN int
}

func (p *fakeProvider) Prefetch(ctx context.Context, query, sessionID string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prefetchN++
	return p.block, p.err
}

func (p *fakeProvider) QueuePrefetch(query, sessionID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queued = append(p.queued, query)
}

func (p *fakeProvider) queuedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.queued)
}

// countingSearcher 记录被调用次数的 MemorySearcher 假件。
type countingSearcher struct {
	calls int
}

func (s *countingSearcher) Search(ctx context.Context, query string, limit int, opts map[string]any) ([]string, error) {
	s.calls++
	return []string{"回退路径的命中"}, nil
}

// passthroughGenerator 原样返回印象文本。
func passthroughGenerator(ctx context.Context, chatIdentity, messageWindow string) (string, error) {
	return messageWindow, nil
}

func newFastInjector(searcher MemorySearcher, generator ImpressionGenerator) *Injector {
	// 固定时钟：CanTrigger 首次恒真，之后不再触发，保证单次调用可控。
	return NewInjector(RecallConfig{
		Enabled:            true,
		WindowSize:         2,
		MaxChars:           2000,
		Limit:              5,
		MinIntervalSeconds: 0,
	}, searcher, generator, func() float64 { return 1000 })
}

func TestInjector_ProviderFastPath(t *testing.T) {
	prov := &fakeProvider{block: "【内部参考】provider 缓存块"}
	searcher := &countingSearcher{}
	inj := newFastInjector(searcher, passthroughGenerator)
	inj.SetProvider(prov)

	msgs := []MessageSnapshot{{SenderName: "张三", Text: "帮我看看昨天说的部署"}}
	out := inj.BuildInjection(context.Background(), "s1", "group", "群", "qq", "g1", "u1", 10, msgs)
	if !strings.Contains(out, "provider 缓存块") {
		t.Fatalf("应采用 provider 快路径结果，实际 %q", out)
	}
	if searcher.calls != 0 {
		t.Fatalf("快路径命中时不应走 MemorySearcher，实际调用 %d 次", searcher.calls)
	}
}

func TestInjector_ProviderMissFallsBack(t *testing.T) {
	prov := &fakeProvider{} // 返回空块
	searcher := &countingSearcher{}
	inj := newFastInjector(searcher, passthroughGenerator)
	inj.SetProvider(prov)

	msgs := []MessageSnapshot{{SenderName: "张三", Text: "昨天说的部署"}}
	out := inj.BuildInjection(context.Background(), "s1", "group", "群", "qq", "g1", "u1", 10, msgs)
	if !strings.Contains(out, "回退路径的命中") {
		t.Fatalf("provider 未命中应回退到 MemorySearcher，实际 %q", out)
	}
	if searcher.calls != 1 {
		t.Fatalf("回退路径应被调用 1 次，实际 %d", searcher.calls)
	}
	// 未命中同时为下一轮预热。
	if prov.queuedCount() != 1 {
		t.Fatalf("未命中应触发 QueuePrefetch 预热，实际 %d", prov.queuedCount())
	}
}

func TestInjector_ProviderErrorFallsBack(t *testing.T) {
	prov := &fakeProvider{err: context.DeadlineExceeded}
	searcher := &countingSearcher{}
	inj := newFastInjector(searcher, passthroughGenerator)
	inj.SetProvider(prov)

	msgs := []MessageSnapshot{{SenderName: "张三", Text: "部署"}}
	out := inj.BuildInjection(context.Background(), "s1", "group", "群", "qq", "g1", "u1", 10, msgs)
	if !strings.Contains(out, "回退路径的命中") {
		t.Fatalf("provider 出错应回退到 MemorySearcher，实际 %q", out)
	}
}

func TestInjector_NoProviderUsesSearcher(t *testing.T) {
	searcher := &countingSearcher{}
	inj := newFastInjector(searcher, passthroughGenerator)

	msgs := []MessageSnapshot{{SenderName: "张三", Text: "部署"}}
	out := inj.BuildInjection(context.Background(), "s1", "group", "群", "qq", "g1", "u1", 10, msgs)
	if !strings.Contains(out, "回退路径的命中") {
		t.Fatalf("无 provider 应走原路径，实际 %q", out)
	}
	if searcher.calls != 1 {
		t.Fatalf("原路径应被调用 1 次，实际 %d", searcher.calls)
	}
}

func TestInjector_EmptyQuerySkipsProvider(t *testing.T) {
	prov := &fakeProvider{block: "缓存块"}
	searcher := &countingSearcher{}
	inj := newFastInjector(searcher, passthroughGenerator)
	inj.SetProvider(prov)

	// 全空白消息 → 查询为空 → 不问 provider，直接走回退。
	out := inj.BuildInjection(context.Background(), "s1", "group", "群", "qq", "g1", "u1", 10,
		[]MessageSnapshot{{SenderName: "张三", Text: "   "}})
	if strings.Contains(out, "缓存块") {
		t.Fatalf("空查询不应采用 provider 结果，实际 %q", out)
	}
	if prov.prefetchN != 0 {
		t.Fatalf("空查询不应调用 Prefetch，实际 %d", prov.prefetchN)
	}
}

// ---- 与内置 provider 的集成（真实 lruCache + queue 语义） ----

func TestBuildQueryFromMessages(t *testing.T) {
	msgs := []MessageSnapshot{
		{SenderName: "a", Text: "第一条"},
		{SenderName: "b", Text: strings.Repeat("长", 300)},
	}
	q := buildQueryFromMessages(msgs)
	if !strings.Contains(q, "第一条") {
		t.Fatalf("查询应包含消息文本，实际 %q", q)
	}
	if len([]rune(q)) > 210 {
		t.Fatalf("查询应被截断到 200 字，实际 %d", len([]rune(q)))
	}
}

// 确保 SetProvider 后注入器并发安全（与 provider 后注入竞态的回归）。
func TestInjector_ConcurrentSetAndBuild(t *testing.T) {
	inj := newFastInjector(&countingSearcher{}, passthroughGenerator)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			inj.SetProvider(&fakeProvider{block: "x"})
		}
	}()
	msgs := []MessageSnapshot{{SenderName: "a", Text: "你好"}}
	for i := 0; i < 50; i++ {
		_ = inj.BuildInjection(context.Background(), "s1", "group", "群", "qq", "g1", "u1", 10, msgs)
	}
	<-done
	_ = time.Now
}
