package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/visibility"
)

// ---- 测试假件 ----

// fakeStore 是可编程的 contracts.MemoryStore 假件。
type fakeStore struct {
	mu        sync.Mutex
	searchFn  func(ctx context.Context, query string, limit int, opts map[string]any) ([]contracts.MemoryHit, error)
	ingested  [][]contracts.MemoryRecord
	ingestErr error
	ingestWG  *sync.WaitGroup // 每次 Ingest 完成时 Done
}

func (s *fakeStore) Search(ctx context.Context, query string, limit int, opts map[string]any) ([]contracts.MemoryHit, error) {
	s.mu.Lock()
	fn := s.searchFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, query, limit, opts)
	}
	return nil, nil
}

func (s *fakeStore) Ingest(ctx context.Context, records []contracts.MemoryRecord) error {
	s.mu.Lock()
	s.ingested = append(s.ingested, records)
	err := s.ingestErr
	s.mu.Unlock()
	if s.ingestWG != nil {
		s.ingestWG.Done()
	}
	return err
}

func (s *fakeStore) Stats(ctx context.Context) (map[string]any, error) { return nil, nil }

// ingestedCount 返回已接收批次数（并发安全，供 waitFor 使用）。
func (s *fakeStore) ingestedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ingested)
}

// slowStore 是检索耗时可控的假件（Prefetch 不被阻塞的度量基准）。
type slowStore struct {
	delay time.Duration
	calls chan struct{}
}

func (s *slowStore) Search(ctx context.Context, query string, limit int, opts map[string]any) ([]contracts.MemoryHit, error) {
	select {
	case s.calls <- struct{}{}:
	default:
	}
	select {
	case <-time.After(s.delay):
		return []contracts.MemoryHit{{ID: "h1", Content: "慢检索结果", Score: 1}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *slowStore) Ingest(ctx context.Context, records []contracts.MemoryRecord) error { return nil }
func (s *slowStore) Stats(ctx context.Context) (map[string]any, error)                  { return nil, nil }

// fakeNotes 是 NoteStore 假件。
type fakeNotes struct {
	hits []contracts.MemoryHit
	adds []string
}

func (n *fakeNotes) SearchAsMemory(ctx context.Context, query string, limit int, aud ...visibility.Audience) []contracts.MemoryHit {
	return n.hits
}

func (n *fakeNotes) Add(ctx context.Context, kind, content, sessionID, tags string, importance int) (uint, error) {
	n.adds = append(n.adds, content)
	return 1, nil
}

// ---- Registry 生命周期 ----

// newTestProvider 构造一个最小可用的测试 provider。
type stubProvider struct{ name string }

func (p *stubProvider) Name() string                                        { return p.name }
func (p *stubProvider) IsAvailable() bool                                   { return true }
func (p *stubProvider) Initialize(ctx context.Context, o InitOptions) error { return nil }
func (p *stubProvider) SystemPromptBlock() string                           { return "stub-block" }
func (p *stubProvider) Prefetch(ctx context.Context, q, s string) (string, error) {
	return "", nil
}
func (p *stubProvider) QueuePrefetch(q, s string)   {}
func (p *stubProvider) RecallStatus() *RecallStatus { return nil }
func (p *stubProvider) SyncTurn(ctx context.Context, u, a, s string, m []Message) error {
	return nil
}
func (p *stubProvider) ToolSchemas() []llm.ToolOption { return nil }
func (p *stubProvider) HandleToolCall(ctx context.Context, n string, args map[string]any) (any, error) {
	return nil, errors.New("stub")
}
func (p *stubProvider) Close(ctx context.Context) error { return nil }

func TestRegistry_RegisterGetList(t *testing.T) {
	r := NewRegistry()
	if names := r.List(); len(names) != 0 {
		t.Fatalf("初始注册表应为空，实际 %v", names)
	}
	r.Register("builtin", func(string) (Provider, error) { return &stubProvider{name: "builtin"}, nil })
	r.Register("honcho", func(string) (Provider, error) { return &stubProvider{name: "honcho"}, nil })

	names := r.List()
	if len(names) != 2 || names[0] != "builtin" || names[1] != "honcho" {
		t.Fatalf("List 应为 [builtin honcho]，实际 %v", names)
	}

	p, err := r.Get("builtin")
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if p.Name() != "builtin" {
		t.Fatalf("名字应为 builtin，实际 %s", p.Name())
	}

	// 每次构造新实例（load 即 new）。
	p2, _ := r.Get("builtin")
	if p == p2 {
		t.Fatal("Get 必须每次返回新实例")
	}

	if _, err := r.Get("nope"); err == nil {
		t.Fatal("未注册名字应报错")
	}
}

func TestRegistry_SetActive(t *testing.T) {
	r := NewRegistry()
	if err := r.SetActive("builtin"); err == nil {
		t.Fatal("激活未注册名字应报错")
	}
	r.Register("builtin", func(string) (Provider, error) { return &stubProvider{name: "builtin"}, nil })
	if err := r.SetActive("builtin"); err != nil {
		t.Fatalf("SetActive 失败: %v", err)
	}
	if got := r.Active(); got != "builtin" {
		t.Fatalf("Active 应为 builtin，实际 %q", got)
	}
}

func TestRegistry_DoubleBindRejected(t *testing.T) {
	r := NewRegistry()
	shared := &stubProvider{name: "shared"}
	if err := r.NewInstanceForAgent("agent-1", shared); err != nil {
		t.Fatalf("首次绑定失败: %v", err)
	}
	// 同一实例绑给第二个 agent：拒绝。
	err := r.NewInstanceForAgent("agent-2", shared)
	if err == nil {
		t.Fatal("同一实例被两个 agent 绑定应报错")
	}
	if !strings.Contains(err.Error(), "拒绝双重绑定") {
		t.Fatalf("错误信息应说明双重绑定，实际 %v", err)
	}
	// 幂等：同一 agent 再次绑定同一实例不报错。
	if err := r.NewInstanceForAgent("agent-1", shared); err != nil {
		t.Fatalf("同 agent 重复绑定应幂等: %v", err)
	}
	// Bound 查询。
	p, ok := r.Bound("agent-1")
	if !ok || p != shared {
		t.Fatal("Bound 应返回 agent-1 的实例")
	}
	if _, ok := r.Bound("agent-2"); ok {
		t.Fatal("agent-2 不应有绑定")
	}
	// Unbind 后实例可复用。
	r.Unbind("agent-1")
	if err := r.NewInstanceForAgent("agent-2", shared); err != nil {
		t.Fatalf("Unbind 后应可重新绑定: %v", err)
	}
}

func TestRegistry_BindByActiveName(t *testing.T) {
	r := NewRegistry()
	r.Register("builtin", func(string) (Provider, error) {
		return &stubProvider{name: "builtin"}, nil
	})
	if err := r.SetActive("builtin"); err != nil {
		t.Fatal(err)
	}

	b1, err := r.Bind("sess-1", "")
	if err != nil {
		t.Fatalf("Bind 失败: %v", err)
	}
	if !b1.Created || b1.Provider.Name() != "builtin" {
		t.Fatalf("首次 Bind 应创建实例，实际 %+v", b1)
	}
	// 幂等复用。
	b2, err := r.Bind("sess-1", "")
	if err != nil {
		t.Fatalf("重复 Bind 失败: %v", err)
	}
	if b2.Created || b2.Provider != b1.Provider {
		t.Fatalf("重复 Bind 应复用实例，实际 %+v", b2)
	}
	// 不同 agent 得到不同实例。
	b3, err := r.Bind("sess-2", "")
	if err != nil {
		t.Fatalf("Bind sess-2 失败: %v", err)
	}
	if b3.Provider == b1.Provider {
		t.Fatal("不同 agent 必须拿到不同实例")
	}
	// 改绑别的名字：拒绝。
	if _, err := r.Bind("sess-1", "honcho"); err == nil {
		t.Fatal("已绑定 agent 改绑其它 provider 应报错")
	}
	// Unbind 之后可以重建。
	r.Unbind("sess-1")
	b4, err := r.Bind("sess-1", "")
	if err != nil {
		t.Fatalf("Unbind 后 Bind 失败: %v", err)
	}
	if !b4.Created {
		t.Fatal("Unbind 后应创建新实例")
	}
}

// ---- Prefetch 缓存 / 不阻塞 ----

func TestBuiltin_PrefetchCachedAndNonBlocking(t *testing.T) {
	store := &slowStore{delay: 300 * time.Millisecond, calls: make(chan struct{}, 8)}
	b := NewBuiltin(store, nil, BuiltinConfig{})
	ctx := context.Background()
	if err := b.Initialize(ctx, InitOptions{SessionID: "s1", AgentContext: "primary"}); err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)

	// 第一次 Prefetch：缓存未命中，必须立即返回（不等慢内核）。
	start := time.Now()
	out, err := b.Prefetch(ctx, "关于项目的记忆", "s1")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Prefetch 失败: %v", err)
	}
	if out != "" {
		t.Fatalf("首次未命中应返回空，实际 %q", out)
	}
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("Prefetch 被慢内核阻塞了（耗时 %v），违反快路径契约", elapsed)
	}

	// 等后台 worker 完成检索并写入缓存。
	//
	// 缓存键包含场合后缀（守嘴机制：群聊与私聊的召回结果必须分开缓存），
	// 所以这里要用与 Prefetch 相同的场合来查。
	waitFor(t, 3*time.Second, func() bool {
		v, ok := b.cache.Get(cacheKey("s1", "关于项目的记忆") + audienceCacheKey(b.currentAudience()))
		return ok && v != ""
	})

	// 第二次 Prefetch：命中缓存，立即返回格式化块。
	start = time.Now()
	out, err = b.Prefetch(ctx, "关于项目的记忆", "s1")
	elapsed = time.Since(start)
	if err != nil {
		t.Fatalf("Prefetch 失败: %v", err)
	}
	if elapsed >= 50*time.Millisecond {
		t.Fatalf("缓存命中应近乎瞬时，实际 %v", elapsed)
	}
	if !strings.Contains(out, "慢检索结果") {
		t.Fatalf("缓存块应包含检索内容，实际 %q", out)
	}
	if !strings.Contains(out, "【内部参考") {
		t.Fatalf("缓存块应带参考标记，实际 %q", out)
	}
	st := b.RecallStatus()
	if st == nil || st.Count != 1 || st.ProviderLabel != "builtin" {
		t.Fatalf("RecallStatus 应反映最后次注入 1 条，实际 %+v", st)
	}
}

func TestBuiltin_PrefetchTrivialPromptSkipped(t *testing.T) {
	store := &slowStore{delay: 50 * time.Millisecond, calls: make(chan struct{}, 8)}
	b := NewBuiltin(store, nil, BuiltinConfig{})
	ctx := context.Background()
	_ = b.Initialize(ctx, InitOptions{SessionID: "s1"})
	defer b.Close(ctx)

	for _, q := range []string{"", "ok", "thanks!", "hi :)", "好的", "/help"} {
		out, err := b.Prefetch(ctx, q, "s1")
		if err != nil {
			t.Fatalf("Prefetch(%q) 失败: %v", q, err)
		}
		if out != "" {
			t.Fatalf("无语义输入 %q 不应召回，实际 %q", q, out)
		}
	}
}

// ---- QueuePrefetch + worker 消费 ----

func TestBuiltin_QueueWorkerConsumesAndSyncTurnLands(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(2) // 1 次后台召回 + 1 次 SyncTurn 写入
	store := &fakeStore{
		searchFn: func(ctx context.Context, query string, limit int, opts map[string]any) ([]contracts.MemoryHit, error) {
			return []contracts.MemoryHit{{ID: "h1", Content: "昨天聊过部署的事"}}, nil
		},
		ingestWG: &wg,
	}
	notes := &fakeNotes{}
	b := NewBuiltin(store, notes, BuiltinConfig{})
	ctx := context.Background()
	if err := b.Initialize(ctx, InitOptions{SessionID: "s1", AgentContext: "primary"}); err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)

	// QueuePrefetch 之后，下一次 Prefetch 应能拿到缓存结果。
	b.QueuePrefetch("部署相关", "s1")
	waitFor(t, 3*time.Second, func() bool {
		v, _ := b.cache.Get(cacheKey("s1", "部署相关") + audienceCacheKey(b.currentAudience()))
		return v != ""
	})
	out, err := b.Prefetch(ctx, "部署相关", "s1")
	if err != nil || !strings.Contains(out, "昨天聊过部署的事") {
		t.Fatalf("排队召回的结果应可被 Prefetch 消费，实际 %q err=%v", out, err)
	}

	// SyncTurn 异步落地到 fake store。
	if err := b.SyncTurn(ctx, "你好", "你好呀", "s1", nil); err != nil {
		t.Fatalf("SyncTurn 失败: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool { return store.ingestedCount() > 0 })

	store.mu.Lock()
	total := 0
	for _, batch := range store.ingested {
		total += len(batch)
	}
	var lastContent string
	if len(store.ingested) > 0 && len(store.ingested[len(store.ingested)-1]) > 0 {
		lastContent = store.ingested[len(store.ingested)-1][0].Content
	}
	store.mu.Unlock()
	if total == 0 {
		t.Fatal("SyncTurn 应落地到 store")
	}
	if !strings.Contains(lastContent, "用户: 你好") || !strings.Contains(lastContent, "助手: 你好呀") {
		t.Fatalf("写入内容应包含双方发言，实际 %q", lastContent)
	}
}

// ---- SyncTurn 丢最旧计数 ----

func TestBuiltin_SyncTurnDropOldest(t *testing.T) {
	store := &fakeStore{
		ingestErr: nil,
		searchFn: func(ctx context.Context, q string, l int, o map[string]any) ([]contracts.MemoryHit, error) {
			return nil, nil
		},
	}
	// 不 Initialize（不启动 worker），让 syncQueue 保持满，纯测队列策略。
	b := NewBuiltin(store, nil, BuiltinConfig{SyncQueueSize: 2})
	_ = context.Background()

	// 直接灌满队列。
	b.syncQueue <- []contracts.MemoryRecord{{Content: "a"}}
	b.syncQueue <- []contracts.MemoryRecord{{Content: "b"}}

	// 第 3 条应挤掉最旧的 "a"。
	if err := b.SyncTurn(context.Background(), "u3", "a3", "s1", nil); err != nil {
		t.Fatalf("SyncTurn 失败: %v", err)
	}
	if got := b.DroppedSyncTurns(); got != 1 {
		t.Fatalf("应记录 1 次丢弃，实际 %d", got)
	}
	// 队列里应是 "b" 与最新一条（顺序：b, 新）。
	first := <-b.syncQueue
	second := <-b.syncQueue
	if len(first) != 1 || first[0].Content != "b" {
		t.Fatalf("最旧的 a 应被丢弃，实际队首 %v", first)
	}
	if len(second) != 1 || second[0].Content != "用户: u3\n助手: a3" {
		t.Fatalf("最新一条应入队，实际 %v", second)
	}
	// 测试结束：排空并停掉（未 Initialize，无 worker 需等待）。
	b.stopOnce.Do(func() { close(b.stopCh) })
}

func TestBuiltin_SyncTurnSkipsNonPrimaryContext(t *testing.T) {
	store := &fakeStore{}
	b := NewBuiltin(store, nil, BuiltinConfig{})
	ctx := context.Background()
	if err := b.Initialize(ctx, InitOptions{SessionID: "s1", AgentContext: "subagent"}); err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	if err := b.SyncTurn(ctx, "hi", "hello", "s1", nil); err != nil {
		t.Fatalf("非 primary 上下文应静默跳过: %v", err)
	}
	if len(b.syncQueue) != 0 {
		t.Fatal("非 primary 上下文不应入队")
	}
}

// ---- SystemPromptBlock 透传 ----

func TestBuiltin_SystemPromptBlock(t *testing.T) {
	b := NewBuiltin(&fakeStore{}, &fakeNotes{}, BuiltinConfig{})
	block := b.SystemPromptBlock()
	if block == "" {
		t.Fatal("内置 provider 应提供静态系统提示")
	}
	if !strings.Contains(block, "query_memory") {
		t.Fatalf("系统提示应说明工具能力，实际 %q", block)
	}
}

// ---- LRU 淘汰 ----

func TestLRUCache_Eviction(t *testing.T) {
	c := newLRUCache(2)
	c.Put("k1", "v1")
	c.Put("k2", "v2")
	// 访问 k1 使 k2 成为最久未访问。
	if v, ok := c.Get("k1"); !ok || v != "v1" {
		t.Fatalf("k1 应命中，实际 %q %v", v, ok)
	}
	c.Put("k3", "v3") // 淘汰 k2
	if _, ok := c.Get("k2"); ok {
		t.Fatal("k2 应已被淘汰")
	}
	if v, ok := c.Get("k1"); !ok || v != "v1" {
		t.Fatal("k1 应保留")
	}
	if v, ok := c.Get("k3"); !ok || v != "v3" {
		t.Fatal("k3 应保留")
	}
	// 覆盖更新。
	c.Put("k1", "v1-updated")
	if v, _ := c.Get("k1"); v != "v1-updated" {
		t.Fatalf("覆盖更新应生效，实际 %q", v)
	}
	if c.Len() != 2 {
		t.Fatalf("容量应保持 2，实际 %d", c.Len())
	}
}

func TestLRUCache_SessionKeyIsolation(t *testing.T) {
	c := newLRUCache(8)
	c.Put(cacheKey("s1", "q"), "结果-s1")
	c.Put(cacheKey("s2", "q"), "结果-s2")
	v1, _ := c.Get(cacheKey("s1", "q"))
	v2, _ := c.Get(cacheKey("s2", "q"))
	if v1 == v2 {
		t.Fatal("不同会话的同查询必须分开缓存")
	}
}

// ---- 工具 ----

func TestBuiltin_ToolSchemas(t *testing.T) {
	b := NewBuiltin(&fakeStore{}, &fakeNotes{}, BuiltinConfig{})
	schemas := b.ToolSchemas()
	if len(schemas) != 3 {
		t.Fatalf("应有 3 个工具，实际 %d", len(schemas))
	}
	want := map[string]bool{"query_memory": false, "note_search": false, "note_add": false}
	for _, s := range schemas {
		if _, ok := want[s.Name]; ok {
			want[s.Name] = true
		}
	}
	for name, seen := range want {
		if !seen {
			t.Fatalf("缺少工具 %s", name)
		}
	}
}

func TestBuiltin_HandleToolCall(t *testing.T) {
	store := &fakeStore{
		searchFn: func(ctx context.Context, query string, limit int, opts map[string]any) ([]contracts.MemoryHit, error) {
			if query == "boom" {
				return nil, fmt.Errorf("检索爆炸")
			}
			return []contracts.MemoryHit{{ID: "h1", Content: "相关记忆", Score: 0.9}}, nil
		},
	}
	notes := &fakeNotes{}
	b := NewBuiltin(store, notes, BuiltinConfig{})
	ctx := context.Background()
	_ = b.Initialize(ctx, InitOptions{SessionID: "s1"})

	// query_memory 成功。
	out, err := b.HandleToolCall(ctx, "query_memory", map[string]any{"query": "记忆", "limit": 2})
	if err != nil {
		t.Fatalf("query_memory 失败: %v", err)
	}
	m := out.(map[string]any)
	if m["success"] != true {
		t.Fatalf("query_memory 应成功，实际 %v", m)
	}

	// query_memory 失败不返回 error（工具失败是正常交互）。
	out, err = b.HandleToolCall(ctx, "query_memory", map[string]any{"query": "boom"})
	if err != nil {
		t.Fatalf("失败结果不应作为 error 返回: %v", err)
	}
	if m := out.(map[string]any); m["success"] != false {
		t.Fatalf("失败查询应返回 success=false，实际 %v", m)
	}

	// note_add 落到 notes。
	out, err = b.HandleToolCall(ctx, "note_add", map[string]any{"content": "记住这件事"})
	if err != nil {
		t.Fatalf("note_add 失败: %v", err)
	}
	if m := out.(map[string]any); m["success"] != true {
		t.Fatalf("note_add 应成功，实际 %v", m)
	}
	if len(notes.adds) != 1 || notes.adds[0] != "记住这件事" {
		t.Fatalf("note_add 应写入笔记，实际 %v", notes.adds)
	}

	// note_search。
	out, _ = b.HandleToolCall(ctx, "note_search", map[string]any{})
	if m := out.(map[string]any); m["success"] != true {
		t.Fatalf("note_search 应成功，实际 %v", m)
	}

	// 未知工具。
	if _, err := b.HandleToolCall(ctx, "unknown", nil); err == nil {
		t.Fatal("未知工具应报错")
	}
}

func TestBuiltin_BothBackendsNilUnavailable(t *testing.T) {
	b := NewBuiltin(nil, nil, BuiltinConfig{})
	if b.IsAvailable() {
		t.Fatal("无任何后端时不可用")
	}
	schemas := b.ToolSchemas()
	if len(schemas) != 0 {
		t.Fatalf("无后端时不应暴露工具，实际 %d", len(schemas))
	}
	out, err := b.Prefetch(context.Background(), "查询", "s1")
	if err != nil || out != "" {
		t.Fatalf("无后端时 Prefetch 应返回空: %q %v", out, err)
	}
}

// waitFor 轮询等待条件成立。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}
