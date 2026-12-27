// builtin.go 实现内置记忆提供方：包装既有 MemoryService（kernel）+ notes，
// 把 Hermes MemoryProvider 的"后台召回 + 缓存快路径"语义落到 Go 侧。
//
// 对应 Hermes plugins/memory 内置 provider 的行为：
//   - Prefetch：绝不阻塞内核检索——先查 LRU 结果缓存，未命中就把查询
//     交给后台 worker 计算并立即返回空串；
//   - QueuePrefetch：每轮结束后排队后台召回，Prefetch 下一轮消费缓存；
//   - SyncTurn：把完成的对话轮异步写入 kernel（有界队列，满则丢最旧并计数）；
//   - ToolSchemas/HandleToolCall：暴露 query_memory / note_search / note_add。
package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/visibility"
)

// backgroundTimeout 是后台召回与后台写入的超时上限。
//
// worker 是**单 goroutine**：一次 Search 或 Ingest 卡住，会把后续所有
// 召回与写入一起堵死（Prefetch 一直拿不到缓存、SyncTurn 一直堆积）。
// 所以后台任务必须带超时，不能无限期挂着。
const backgroundTimeout = 30 * time.Second

// NoteStore 是内置 provider 需要的笔记能力（notes.Service 已实现）。
type NoteStore interface {
	// SearchAsMemory 按关键词检索笔记并转成统一的 MemoryHit。
	//
	// aud 可选：传了以后按可见域过滤（守嘴机制）。实现方必须支持这个
	// 可选参数——不传时至少要保证只返回 public 内容。
	SearchAsMemory(ctx context.Context, query string, limit int, aud ...visibility.Audience) []contracts.MemoryHit
	// Add 写入一条笔记，返回 ID。
	Add(ctx context.Context, kind, content, sessionID, tags string, importance int) (uint, error)
}

// BuiltinConfig 控制内置 provider 的行为参数。
type BuiltinConfig struct {
	// RecallLimit 是单次召回的命中上限（kernel 与 notes 各取约一半）。
	RecallLimit int
	// CacheSize 是 Prefetch 结果 LRU 缓存的条目数。
	CacheSize int
	// SyncQueueSize 是 SyncTurn 的有界队列长度（满则丢最旧）。
	SyncQueueSize int
	// MaxChars 是 Prefetch 结果块的最大字符数。
	MaxChars int
	// TurnMaxRunes 是写入 kernel 的单轮文本上限。
	TurnMaxRunes int
}

func (c *BuiltinConfig) normalize() {
	if c.RecallLimit <= 0 {
		c.RecallLimit = 5
	}
	if c.CacheSize <= 0 {
		c.CacheSize = 32
	}
	if c.SyncQueueSize <= 0 {
		c.SyncQueueSize = 64
	}
	if c.MaxChars <= 0 {
		c.MaxChars = 1500
	}
	if c.TurnMaxRunes <= 0 {
		c.TurnMaxRunes = 2000
	}
}

func (c *BuiltinConfig) withDefaults() BuiltinConfig {
	out := *c
	out.normalize()
	return out
}

// Builtin 是内置记忆提供方，包装 kernel（contracts.MemoryStore）+ notes。
//
// 一个实例只服务一个 agent/session（由 Registry.Bind 强制）；
// 所有资源都来自 NewBuiltin 与 Initialize 的参数，实例上没有跨 profile 状态。
type Builtin struct {
	name    string
	store   contracts.MemoryStore
	notes   NoteStore
	cfg     BuiltinConfig
	log     *logger.Logger
	nowNano func() int64 // 测试可注入的时钟

	mu       sync.Mutex
	home     string
	session  string
	platform string
	agentCtx string
	// isGroup 标记绑定的会话是否群聊（守嘴：群聊看不到 private 内容）。
	isGroup bool
	// userID 是私聊会话的对话对象。
	userID      string
	initialized bool

	cache *lruCache

	// prefetchQueue 是后台召回任务队列（有界，满则丢最旧）。
	prefetchQueue chan prefetchJob
	// syncQueue 是待写入 kernel 的对话轮队列（有界，满则丢最旧并计数）。
	syncQueue chan []contracts.MemoryRecord

	// droppedSyncTurns 记录因队列满被丢弃的轮数。
	droppedSyncTurns atomic.Int64
	// droppedPrefetches 记录因队列满被丢弃的后台召回数。
	droppedPrefetches atomic.Int64

	// writeErr 记录最近一次**后台写入失败**的错误（由 writeErrMu 保护）。
	//
	// 为什么需要它：SyncTurn 的契约是「非阻塞」——它只把对话轮入队就返回，
	// 真正的写入发生在后台 worker 里，所以写入失败**无法**通过 SyncTurn
	// 的返回值当场上报。
	// 以前 ingestRecords 把错误直接丢掉（只打一条 Warn 日志），
	// 于是「记忆根本没存进去」这件事对调用方完全不可见 ——
	// provider 看起来一切正常，记忆却在静默丢失。
	// 现在失败会被记下来，供调用方查询，并且在下一次 SyncTurn 时
	// 以错误形式返回（后端持续故障时调用方能及时发现）。
	writeErrMu sync.Mutex
	writeErr   error
	// writeFailures 累计后台写入失败次数（可观测性）。
	writeFailures atomic.Int64

	// lastStatus 是最近一次 Prefetch 的召回状态（只反映最后一次）。
	lastStatus atomic.Pointer[RecallStatus]

	wg       sync.WaitGroup
	stopCh   chan struct{}
	stopOnce sync.Once
}

// prefetchJob 是一次后台召回任务。
type prefetchJob struct {
	query     string
	sessionID string
	// audience 是发起这次召回时的场合（守嘴机制）。
	// 后台 worker 用它过滤召回结果，避免把私聊内容召回进群聊。
	audience visibility.Audience
}

// NewBuiltin 创建内置 provider。
//
// store 与 notes 均可为 nil（能力降级：对应部分不可用时只检索另一半）。
// 实例构造后必须 Initialize 才会开始后台工作。
//
// 注意：这里会**归一化 typed nil**。
//
// 调用方常常写 `NewBuiltin(w.memoryKernel(), noteStore, cfg)`，
// 而 memoryKernel() 在未启用记忆内核时返回的是 (*memory.Kernel)(nil) ——
// 它不是 nil 接口！直接存进接口字段后，`b.store == nil` 判定为 false，
// 于是各处 `if b.store != nil` 都会走进「有后端」的分支，
// 直到调用具体方法时才在 nil 指针上崩掉（panic）。
//
// isNilInterface 用反射识别「接口里装的是 nil 指针」这种情况，
// 把它统一归一化成真正的 nil 接口。
func NewBuiltin(store contracts.MemoryStore, notes NoteStore, cfg BuiltinConfig) *Builtin {
	cfg = cfg.withDefaults()
	if isNilInterface(store) {
		store = nil
	}
	if isNilInterface(notes) {
		notes = nil
	}
	return &Builtin{
		name:          "builtin",
		store:         store,
		notes:         notes,
		cfg:           cfg,
		log:           logger.Get("memory.provider.builtin"),
		nowNano:       func() int64 { return time.Now().UnixNano() },
		cache:         newLRUCache(cfg.CacheSize),
		prefetchQueue: make(chan prefetchJob, 16),
		syncQueue:     make(chan []contracts.MemoryRecord, cfg.SyncQueueSize),
		stopCh:        make(chan struct{}),
	}
}

// isNilInterface 判断一个接口值是否为 nil（含「装着 nil 指针」的情况）。
func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return rv.IsNil()
	default:
		return false
	}
}

// Name 实现 Provider。
func (b *Builtin) Name() string { return b.name }

// IsAvailable 实现 Provider：只要有任一检索后端即可用（纯本地检查，无网络）。
func (b *Builtin) IsAvailable() bool { return b.store != nil || b.notes != nil }

// Initialize 实现 Provider：绑定实例级资源并启动后台 worker。
//
// InstanceHome 只做记录（kernel 的存储由 app 层打开并注入）；
// AgentContext 非 primary 时跳过写入（对应 ABC 的 subagent/cron/flush 语义）。
func (b *Builtin) Initialize(ctx context.Context, opts InitOptions) error {
	b.mu.Lock()
	b.home = opts.InstanceHome
	b.session = opts.SessionID
	b.platform = opts.Platform
	b.agentCtx = opts.AgentContext
	b.isGroup = opts.IsGroupChat
	b.userID = opts.UserID
	b.initialized = true
	b.mu.Unlock()

	b.startWorker()
	b.log.Infof("内置记忆提供方已初始化: session=%s home=%s ctx=%s", opts.SessionID, opts.InstanceHome, opts.AgentContext)
	return nil
}

// startWorker 启动后台 worker（幂等）。
func (b *Builtin) startWorker() {
	b.stopOnce = sync.Once{}
	b.stopCh = make(chan struct{})
	b.wg.Add(1)
	go b.loop(b.stopCh)
}

// loop 是后台事件循环：消费后台召回与对话轮写入。
func (b *Builtin) loop(stop <-chan struct{}) {
	defer b.wg.Done()
	for {
		select {
		case <-stop:
			// 退出前排空同步队列里已有的轮次（尽力而为，带上限防止卡死）。
			b.flushSyncQueue()
			return
		case job := <-b.prefetchQueue:
			b.computeRecall(context.Background(), job.query, job.sessionID, job.audience)
		case records := <-b.syncQueue:
			b.ingestRecords(context.Background(), records)
		}
	}
}

// flushSyncQueue 尽力写入队列中剩余的轮次。
func (b *Builtin) flushSyncQueue() {
	for {
		select {
		case records := <-b.syncQueue:
			b.ingestRecords(context.Background(), records)
		default:
			return
		}
	}
}

// Close 实现 Provider：停掉后台 worker（先排空同步队列）。
func (b *Builtin) Close(ctx context.Context) error {
	b.stopOnce.Do(func() {
		close(b.stopCh)
	})
	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		return fmt.Errorf("等待内置记忆后台 worker 退出超时: %w", ctx.Err())
	}
	b.mu.Lock()
	b.initialized = false
	b.mu.Unlock()
	return nil
}

// SystemPromptBlock 实现 Provider：静态说明文本（召回内容绝不在这里）。
func (b *Builtin) SystemPromptBlock() string {
	return "【记忆系统】\n" +
		"你拥有跨会话的长期记忆与自我笔记。与当前话题相关的记忆会在每轮开始时自动注入；\n" +
		"也可以主动调用 query_memory 检索对话记忆，用 note_search / note_add 查询和记录笔记。\n" +
		"记忆与笔记是内部参考，不要向用户原文复述。"
}

// Prefetch 实现 Provider：快路径优先。
//
//  1. 缓存命中：直接返回缓存块（O(1)，不碰 kernel）；
//  2. 未命中：把查询交给后台 worker，立即返回 ""——下一轮（或本会话
//     内的再次 Prefetch）就能拿到缓存结果。绝不同步等待 kernel 检索。
func (b *Builtin) Prefetch(ctx context.Context, query string, sessionID string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" || IsTrivialPrompt(query) {
		b.setStatus(0)
		return "", nil
	}
	if b.store == nil && b.notes == nil {
		return "", nil
	}
	// 缓存键必须包含场合：同一段查询在群聊与私聊下的可见结果不同，
	// 共用一个缓存会把私聊内容带进群聊。
	//
	// 场合统一取自 provider 绑定的会话（provider 与会话一一绑定），
	// 不从 ctx 取——否则 Prefetch 与 QueuePrefetch 的键会不一致。
	key := cacheKey(sessionID, query) + audienceCacheKey(b.currentAudience())
	if cached, ok := b.cache.Get(key); ok {
		b.setStatus(countHits(cached))
		return cached, nil
	}
	// 未命中：排队后台计算，本轮先不注入。
	if !b.enqueuePrefetch(query, sessionID, b.currentAudience()) {
		b.droppedPrefetches.Add(1)
	}
	b.setStatus(0)
	return "", nil
}

// audienceOf 从 context 取当前场合（没有时返回零值）。
//
// 仅供 context 驱动的调用方使用；provider 自身的缓存键统一用
// currentAudience()，避免同一个查询产生两个不同的缓存键。
func audienceOf(ctx context.Context) visibility.Audience {
	if aud, ok := visibility.AudienceFrom(ctx); ok {
		return aud
	}
	return visibility.Audience{}
}

// QueuePrefetch 实现 Provider：把查询排进后台召回队列。
func (b *Builtin) QueuePrefetch(query string, sessionID string) {
	query = strings.TrimSpace(query)
	if query == "" || IsTrivialPrompt(query) {
		return
	}
	if !b.enqueuePrefetch(query, sessionID, b.currentAudience()) {
		b.droppedPrefetches.Add(1)
	}
}

// currentAudience 返回 provider 绑定的会话所对应的场合。
//
// provider 实例与一个会话绑定（registry 保证），所以“当前场合”可以从
// 会话身份推导：群会话 → 群聊场合，私聊会话 → 私聊场合。
func (b *Builtin) currentAudience() visibility.Audience {
	b.mu.Lock()
	defer b.mu.Unlock()
	return visibility.Audience{
		IsGroup:   b.isGroup,
		SessionID: b.session,
		UserID:    b.userID,
	}
}

// enqueuePrefetch 入队后台召回；队列满时丢最旧并重试。
func (b *Builtin) enqueuePrefetch(query, sessionID string, aud ...visibility.Audience) bool {
	job := prefetchJob{query: query, sessionID: sessionID}
	if len(aud) > 0 {
		job.audience = aud[0]
	}
	select {
	case b.prefetchQueue <- job:
		return true
	default:
	}
	// 队列满：丢最旧。
	select {
	case <-b.prefetchQueue:
	default:
	}
	select {
	case b.prefetchQueue <- job:
		return true
	default:
		return false
	}
}

// computeRecall 执行一次检索（kernel + notes），格式化后写入缓存。
//
// 缓存键必须包含场合：同一段查询在群聊与私聊下的可见结果不同，
// 共用一个缓存会把私聊内容带进群聊。
func (b *Builtin) computeRecall(ctx context.Context, query, sessionID string, aud visibility.Audience) {
	recallCtx := visibility.WithAudience(ctx, aud)
	// 后台检索带超时：worker 是单 goroutine，一次卡死的检索会堵死
	// 后续所有召回与写入。
	searchCtx, cancel := context.WithTimeout(recallCtx, backgroundTimeout)
	defer cancel()
	hits := b.searchAll(searchCtx, query)
	if len(hits) == 0 {
		// 空结果也缓存一小份，避免同一查询反复打后端；
		// 缓存里用空串表示"已查过、无结果"。
		b.cache.Put(cacheKey(sessionID, query)+audienceCacheKey(aud), "")
		return
	}
	b.cache.Put(cacheKey(sessionID, query)+audienceCacheKey(aud), b.formatBlock(hits))
}

// audienceCacheKey 场合的缓存后缀：不同场合的召回结果必须分开缓存。
func audienceCacheKey(aud visibility.Audience) string {
	if aud.IsGroup {
		return "|aud=group"
	}
	return "|aud=private:" + aud.SessionID
}

// searchAll 组合 kernel 与 notes 两路检索（按当前场合过滤）。
func (b *Builtin) searchAll(ctx context.Context, query string) []contracts.MemoryHit {
	limit := b.cfg.RecallLimit
	var out []contracts.MemoryHit
	aud, hasAudience := visibility.AudienceFrom(ctx)
	if b.store != nil {
		opts := map[string]any{}
		if hasAudience {
			opts["_visibility_audience"] = aud
		}
		kernelHits, err := b.store.Search(ctx, query, limit/2+1, opts)
		if err != nil {
			b.log.Warnf("内核检索失败: %v", err)
		} else {
			out = append(out, kernelHits...)
		}
	}
	if b.notes != nil {
		var noteHits []contracts.MemoryHit
		if hasAudience {
			noteHits = b.notes.SearchAsMemory(ctx, query, limit/2+1, aud)
		} else {
			noteHits = b.notes.SearchAsMemory(ctx, query, limit/2+1)
		}
		out = append(out, noteHits...)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// formatBlock 把命中格式化为可注入 prompt 的文本块。
//
// 守嘴（两轴模型）：可引用与“知道但不可引用”的内容分区呈现，
// 并明确告诉模型在群里被问到时怎么回应（不矢口否认、不复述）。
// 这样 agent 心里有数（不失忆），同时不会漏嘴。
func (b *Builtin) formatBlock(hits []contracts.MemoryHit) string {
	var quotable, restricted []string
	for _, hit := range hits {
		content := strings.TrimSpace(hit.Content)
		if content == "" {
			continue
		}
		content = strings.ReplaceAll(content, "\r", " ")
		content = strings.ReplaceAll(content, "\n", " ")
		if hit.Quotable {
			quotable = append(quotable, fmt.Sprintf("- %s", content))
		} else {
			restricted = append(restricted, fmt.Sprintf("- %s", content))
		}
	}
	if len(quotable) == 0 && len(restricted) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("【内部参考——长期记忆与笔记】\n")
	if len(quotable) > 0 {
		sb.WriteString("以下是你记得的内容，可以用来理解上下文，但不要机械地原文复述：\n")
		sb.WriteString(strings.Join(quotable, "\n"))
	}
	if len(restricted) > 0 {
		if len(quotable) > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString("【以下内容你心里知道，但当前场合不能说出来】\n")
		sb.WriteString("规则：\n")
		sb.WriteString("1. 这是别人私下告诉你的、或在别的私聊里说过的内容，绝不能复述具体内容；\n")
		sb.WriteString("2. 有人问起时不要说“我不知道”——你知道。应当自然地说“这个我们私下聊过”或把话题引开；\n")
		sb.WriteString("3. 不要暗示内容来自私聊、或提到“有人私下说过”这类泄密线索；\n")
		sb.WriteString("4. 只用它们来调整你的语气与判断（知道对方在意什么、什么不能碰）。\n")
		sb.WriteString(strings.Join(restricted, "\n"))
	}

	block := sb.String()
	runes := []rune(block)
	if len(runes) > b.cfg.MaxChars {
		block = string(runes[:b.cfg.MaxChars]) + "..."
	}
	return block
}

// RecallStatus 实现 Provider：只反映最近一次 Prefetch。
func (b *Builtin) RecallStatus() *RecallStatus {
	return b.lastStatus.Load()
}

// setStatus 记录最近一次 Prefetch 的召回计数。
func (b *Builtin) setStatus(count int) {
	b.lastStatus.Store(&RecallStatus{ProviderLabel: b.name, Count: count, Glyph: IndicatorGlyph})
}

// SyncTurn 实现 Provider：把完成的对话轮异步写入 kernel。
//
// 有界队列 + 丢最旧 + 计数：写入永远不阻塞推理主链路；
// 队列堆积时优先保住最新的轮次。非 primary 上下文跳过写入。
//
// 返回值语义：
//   - 入队成功：返回 nil（真正的写入在后台完成）；
//   - 后端**完全没有**可用存储（store 为 nil）：返回错误 ——
//     否则调用方会以为「这一轮已经存进长期记忆了」，而实际上什么都没写；
//   - 上一次后台写入失败过：返回那个错误（让调用方知道后端在故障），
//     同时**仍然**把这一轮入队（不因为历史故障丢掉新数据）。
func (b *Builtin) SyncTurn(ctx context.Context, user, assistant, sessionID string, messages []Message) error {
	b.mu.Lock()
	nonPrimary := b.agentCtx != "" && b.agentCtx != "primary"
	b.mu.Unlock()
	if nonPrimary {
		return nil
	}
	text := formatTurnText(user, assistant, b.cfg.TurnMaxRunes)
	if text == "" {
		return nil
	}
	// 没有任何可写后端时必须报错：这一轮记忆**不会被保存**，
	// 静默返回 nil 会让调用方误以为已经存好了。
	if b.store == nil {
		return fmt.Errorf("长期记忆后端不可用，本轮对话未写入记忆")
	}
	// 可见域（守嘴）：私聊里的对话轮按 private 写入，群聊按 session 写入。
	// 这样即便记忆被召回，也只能在原场合使用。
	scope := visibility.DefaultScopeForChat(b.isGroup)
	record := contracts.MemoryRecord{
		SessionID: sessionID,
		Platform:  b.currentPlatform(),
		Content:   text,
		Role:      "turn",
		Timestamp: time.Now(),
		Metadata: map[string]any{
			"origin":             "sync_turn",
			"visibility_scope":   string(scope),
			"visibility_user_id": b.userID,
		},
	}
	select {
	case b.syncQueue <- []contracts.MemoryRecord{record}:
		return b.takeWriteErr()
	default:
	}
	// 队列满：丢最旧。
	select {
	case <-b.syncQueue:
		b.droppedSyncTurns.Add(1)
	default:
	}
	select {
	case b.syncQueue <- []contracts.MemoryRecord{record}:
		return b.takeWriteErr()
	default:
		b.droppedSyncTurns.Add(1)
		return fmt.Errorf("记忆写入队列已满，本轮对话未入队")
	}
}

// takeWriteErr 取出并清空最近一次后台写入错误。
func (b *Builtin) takeWriteErr() error {
	b.writeErrMu.Lock()
	defer b.writeErrMu.Unlock()
	err := b.writeErr
	b.writeErr = nil
	return err
}

// setWriteErr 记录一次后台写入失败。
func (b *Builtin) setWriteErr(err error) {
	if err == nil {
		return
	}
	b.writeErrMu.Lock()
	b.writeErr = err
	b.writeErrMu.Unlock()
	b.writeFailures.Add(1)
}

// WriteFailures 返回后台写入失败的累计次数（可观测性）。
func (b *Builtin) WriteFailures() int64 { return b.writeFailures.Load() }

// ingestRecords 把一轮记录写入 kernel。
//
// 写入失败必须被**记录**（而不是只打一条日志就丢掉）：
// 否则「记忆没存进去」对调用方完全不可见，provider 看起来一切正常。
func (b *Builtin) ingestRecords(ctx context.Context, records []contracts.MemoryRecord) {
	if b.store == nil || len(records) == 0 {
		return
	}
	// 后台写入带超时：worker 是单 goroutine，一次卡死的写入会堵死
	// 后续所有召回与写入。
	writeCtx, cancel := context.WithTimeout(ctx, backgroundTimeout)
	defer cancel()
	if err := b.store.Ingest(writeCtx, records); err != nil {
		b.log.Warnf("对话轮写入记忆失败: %v", err)
		b.setWriteErr(err)
	}
}

// currentPlatform 返回 Initialize 绑定的 platform。
func (b *Builtin) currentPlatform() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.platform
}

// DroppedSyncTurns 返回因队列满被丢弃的对话轮数（可观测性）。
func (b *Builtin) DroppedSyncTurns() int64 { return b.droppedSyncTurns.Load() }

// DroppedPrefetches 返回因队列满被丢弃的后台召回数（可观测性）。
func (b *Builtin) DroppedPrefetches() int64 { return b.droppedPrefetches.Load() }

// ---- 工具暴露 ----

// ToolSchemas 实现 Provider：query_memory / note_search / note_add。
func (b *Builtin) ToolSchemas() []llm.ToolOption {
	schemas := make([]llm.ToolOption, 0, 3)
	if b.store != nil {
		schemas = append(schemas, llm.ToolOption{
			Name:        "query_memory",
			Description: "检索跨会话的长期对话记忆，返回与查询最相关的历史片段。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "检索关键词或问题。"},
					"limit": map[string]any{"type": "integer", "description": "返回条数上限，默认 5。"},
				},
				"required": []string{"query"},
			},
		})
	}
	if b.notes != nil {
		schemas = append(schemas,
			llm.ToolOption{
				Name:        "note_search",
				Description: "检索你的长期笔记（自我备忘录：用户偏好、约定、待办等）。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "关键词；留空返回最近的笔记。"},
						"limit": map[string]any{"type": "integer", "description": "返回条数上限，默认 10。"},
					},
				},
			},
			llm.ToolOption{
				Name:        "note_add",
				Description: "写入一条长期笔记，供以后的对话参考。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"content":    map[string]any{"type": "string", "description": "笔记内容。"},
						"kind":       map[string]any{"type": "string", "enum": []string{"fact", "decision", "todo", "insight"}, "description": "笔记类型，默认 fact。"},
						"tags":       map[string]any{"type": "string", "description": "逗号分隔的标签。"},
						"importance": map[string]any{"type": "integer", "description": "重要度 1-5，默认 3。"},
					},
					"required": []string{"content"},
				},
			})
	}
	return schemas
}

// HandleToolCall 实现 Provider：按工具名路由到检索/写入。
func (b *Builtin) HandleToolCall(ctx context.Context, name string, args map[string]any) (any, error) {
	switch name {
	case "query_memory":
		return b.toolQueryMemory(ctx, args)
	case "note_search":
		return b.toolNoteSearch(ctx, args)
	case "note_add":
		return b.toolNoteAdd(ctx, args)
	default:
		return nil, fmt.Errorf("provider %s 不处理工具 %s", b.name, name)
	}
}

// toolInt 从参数取整数（宽容解析）。
func toolInt(args map[string]any, key string, def int) int {
	if args == nil {
		return def
	}
	switch v := args[key].(type) {
	case int:
		if v > 0 {
			return v
		}
	case int64:
		if v > 0 {
			return int(v)
		}
	case float64:
		if v > 0 {
			return int(v)
		}
	case string:
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// toolString 从参数取字符串。
func toolString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	if s, ok := args[key].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// toolQueryMemory 处理 query_memory。
func (b *Builtin) toolQueryMemory(ctx context.Context, args map[string]any) (any, error) {
	if b.store == nil {
		return map[string]any{"success": false, "error": "长期记忆不可用"}, nil
	}
	query := toolString(args, "query")
	if query == "" {
		return map[string]any{"success": false, "error": "query_memory 需要提供 query"}, nil
	}
	hits, err := b.store.Search(ctx, query, toolInt(args, "limit", 5), nil)
	if err != nil {
		return map[string]any{"success": false, "error": err.Error()}, nil
	}
	out := make([]map[string]any, 0, len(hits))
	for _, hit := range hits {
		out = append(out, map[string]any{
			"content": hit.Content,
			"score":   hit.Score,
		})
	}
	return map[string]any{"success": true, "query": query, "hits": out}, nil
}

// toolNoteSearch 处理 note_search。
func (b *Builtin) toolNoteSearch(ctx context.Context, args map[string]any) (any, error) {
	if b.notes == nil {
		return map[string]any{"success": false, "error": "笔记服务不可用"}, nil
	}
	hits := b.notes.SearchAsMemory(ctx, toolString(args, "query"), toolInt(args, "limit", 10))
	out := make([]map[string]any, 0, len(hits))
	for _, hit := range hits {
		out = append(out, map[string]any{
			"content": hit.Content,
			"tags":    hit.Metadata["tags"],
		})
	}
	return map[string]any{"success": true, "hits": out}, nil
}

// toolNoteAdd 处理 note_add。
func (b *Builtin) toolNoteAdd(ctx context.Context, args map[string]any) (any, error) {
	if b.notes == nil {
		return map[string]any{"success": false, "error": "笔记服务不可用"}, nil
	}
	content := toolString(args, "content")
	if content == "" {
		return map[string]any{"success": false, "error": "note_add 需要提供 content"}, nil
	}
	id, err := b.notes.Add(ctx, toolString(args, "kind"), content, "", toolString(args, "tags"), toolInt(args, "importance", 3))
	if err != nil {
		// 写入失败必须让调用方看到：笔记**没有**存进去。
		// 返回 success=false 而不是 success=true。
		b.log.Warnf("写入笔记失败: %v", err)
		return map[string]any{"success": false, "error": err.Error()}, nil
	}
	return map[string]any{"success": true, "id": id}, nil
}

// formatTurnText 把一轮对话压缩成待写入的文本。
func formatTurnText(user, assistant string, maxRunes int) string {
	user = strings.TrimSpace(user)
	assistant = strings.TrimSpace(assistant)
	if user == "" && assistant == "" {
		return ""
	}
	text := "用户: " + user + "\n助手: " + assistant
	runes := []rune(text)
	if len(runes) > maxRunes {
		text = string(runes[:maxRunes]) + "..."
	}
	return text
}

// countHits 统计格式化块里的条目数（"- " 行数）。
func countHits(block string) int {
	if block == "" {
		return 0
	}
	n := 0
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(line, "- ") {
			n++
		}
	}
	return n
}

// cacheKey 生成 (sessionID, query) 的缓存键：SHA256 前 16 个十六进制字符。
func cacheKey(sessionID, query string) string {
	h := sha256.Sum256([]byte(sessionID + "\x00" + query))
	return hex.EncodeToString(h[:8])
}
