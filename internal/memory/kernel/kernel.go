// Package kernel 是记忆系统的对外门面（facade），组合 store、vector、graph、
// retrieval、embedding、profile 子系统，实现 contracts.MemoryStore 接口。
//
// 对应 Python 版 A_memorix/core/runtime/runtime_facade.py 的 RuntimeFacade 与
// sdk_memory_kernel.py 的 SDKMemoryKernel：
//   - Ingest：写入记忆段落、实体、关系，生成向量；
//   - Search：双路检索（向量 + BM25/FTS），RRF 融合，阈值过滤；
//   - Stats：返回记忆统计信息；
//   - Admin：ListParagraphs、DeleteParagraph、RebuildVectors、ExportBundle、ImportBundle。
package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/memory/embedding"
	"github.com/maibot/maibot/internal/memory/graph"
	"github.com/maibot/maibot/internal/memory/retrieval"
	"github.com/maibot/maibot/internal/memory/store"
	"github.com/maibot/maibot/internal/memory/vector"
	mempaths "github.com/maibot/maibot/internal/paths"
	"github.com/maibot/maibot/internal/visibility"
)

var log = logger.Get("memory.kernel")

// Kernel 是记忆系统内核，实现 contracts.MemoryStore。
type Kernel struct {
	mu       sync.RWMutex
	cfg      config.AMemorixConfig
	llm      *llm.Manager
	metadata *store.Metadata
	pools    *vector.DualPools
	graph    *graph.Store
	embed    *embedding.Manager
	ready    bool
}

// Open 打开或创建记忆内核。
//
// 对应 Python 版 RuntimeFacade 的初始化流程。
func Open(cfg config.AMemorixConfig, llmMgr *llm.Manager) (*Kernel, error) {
	dataDir := cfg.Storage.DataDir
	if dataDir == "" {
		dataDir = "data/a-memorix"
	}
	if !filepath.IsAbs(dataDir) {
		dataDir = mempaths.Instance(dataDir)
	}

	meta, err := store.Open(dataDir)
	if err != nil {
		return nil, fmt.Errorf("打开记忆存储失败: %w", err)
	}

	dimension := cfg.Embedding.Dimension
	if dimension <= 0 {
		dimension = 1024
	}
	pools, err := vector.NewDualPools(dimension)
	if err != nil {
		return nil, fmt.Errorf("创建向量池失败: %w", err)
	}

	g := graph.NewStore()

	var embMgr *embedding.Manager
	if llmMgr != nil {
		embMgr = embedding.New(llmMgr, cfg.Embedding)
	}

	k := &Kernel{
		cfg:      cfg,
		llm:      llmMgr,
		metadata: meta,
		pools:    pools,
		graph:    g,
		embed:    embMgr,
	}

	log.Infof("记忆内核就绪: dataDir=%s, dim=%d, fts=%s", dataDir, dimension, meta.FTSMode())
	return k, nil
}

// Close 关闭记忆内核，释放资源。
func (k *Kernel) Close() error {
	if k.metadata != nil {
		return k.metadata.Close()
	}
	return nil
}

// Start 启动后台任务（当前为空操作，预留 auto-save 等）。
func (k *Kernel) Start(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ready = true
	log.Info("记忆内核已启动")
	return nil
}

// Stop 停止后台任务。
func (k *Kernel) Stop(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ready = false
	log.Info("记忆内核已停止")
	return nil
}

// IsReady 返回内核是否已就绪。
func (k *Kernel) IsReady() bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.ready
}

// Ingest 写入记忆记录，对应 contracts.MemoryStore.Ingest。
//
// 对应 Python版 MemoryIngestService.ingest_text_raw：
//  1. 计算段落 hash；
//  2. 写入元数据；
//  3. 生成并写入向量；
//  4. 提取实体与关系。
func (k *Kernel) Ingest(ctx context.Context, records []contracts.MemoryRecord) error {
	if len(records) == 0 {
		return nil
	}
	for _, record := range records {
		if err := k.ingestOne(ctx, record); err != nil {
			return fmt.Errorf("写入记忆失败 (session=%s): %w", record.SessionID, err)
		}
	}
	return nil
}

func (k *Kernel) ingestOne(ctx context.Context, record contracts.MemoryRecord) error {
	content := strings.TrimSpace(record.Content)
	if content == "" {
		return nil
	}

	hash := computeHash(content)
	source := buildSource(record)

	// 构建元数据
	//
	// visibility_scope 是守嘴机制的落库字段：检索时据此判断该条记忆
	// 能否在“当前这次发言的场合”被引用。
	//
	// 未显式给出时的推断规则：
	//   - 无 session_id（全局记忆）→ public：它本来就不属于任何会话，
	//     只能当公开信息用；
	//   - 有 session_id → session：绑定在某个会话上，默认只在本会话可见。
	//
	// 注意：绝不因为“缺字段”就把内容当成公开——那是老数据的写法，
	// 但缺字段本身不足以证明它可以公开。
	scope := visibility.ScopeSession
	if raw := getStringFromMetadataMust(record.Metadata, "visibility_scope"); raw != "" {
		scope = visibility.ParseScope(raw, visibility.ScopeSession)
	} else if strings.TrimSpace(record.SessionID) == "" {
		scope = visibility.ScopePublic
	}
	metadata := map[string]any{
		"session_id":       record.SessionID,
		"platform":         record.Platform,
		"user_id":          record.UserID,
		"group_id":         record.GroupID,
		"role":             record.Role,
		"timestamp":        record.Timestamp.Unix(),
		"visibility_scope": string(scope),
	}
	for key, value := range record.Metadata {
		metadata[key] = value
	}

	// 写入段落元数据
	if err := k.metadata.AddParagraph(hash, content, source, metadata); err != nil {
		return err
	}

	// 生成并写入向量
	if k.embed != nil {
		emb, err := k.embed.Encode(ctx, content)
		if err != nil {
			log.Warnf("生成嵌入失败，跳过向量写入: %v", err)
		} else {
			if err := k.pools.Paragraph.Add(hash, emb); err != nil {
				log.Warnf("写入段落向量失败: %v", err)
			}
		}
	}

	// 提取实体（简单按空格分词）
	//
	// 实体与关系是**派生数据**：它们服务于图谱扩展与画像，
	// 写失败不应该让整条记忆写入失败（正文已经落库了）。
	// 所以这里只记日志，不中断 —— 但错误不再被完全吞掉。
	entities := extractEntities(content)
	for _, name := range entities {
		entityHash := computeHash(strings.ToLower(name))
		if err := k.metadata.AddEntity(entityHash, name, hash); err != nil {
			log.Warnf("写入实体失败 (name=%s): %v", name, err)
		}
		// 写入实体向量
		if k.embed != nil {
			emb, err := k.embed.Encode(ctx, name)
			if err != nil {
				log.Warnf("生成实体嵌入失败 (name=%s): %v", name, err)
				continue
			}
			if err := k.pools.Graph.Add(entityHash, emb); err != nil {
				log.Warnf("写入实体向量失败 (name=%s): %v", name, err)
			}
		}
	}

	return nil
}

// Search 检索记忆，对应 contracts.MemoryStore.Search。
//
// 对应 Python 版 DualPathRetriever.retrieve：
//  1. 生成查询向量；
//  2. 向量检索 Top-K 段落；
//  3. BM25/FTS 稀疏检索 Top-K 段落；
//  4. RRF 融合；
//  5. 阈值过滤；
//  6. 按可见域标注“可知道 / 可引用”后返回。
//
// 守嘴机制（第 6 步）：不按可见域把内容整个丢掉，而是分成两档——
// agent 该知道的都返回（不失忆），但当前场合不能说的会被标记为
// Quotable=false，由调用方决定如何以“不泄露”的方式呈现。
func (k *Kernel) Search(ctx context.Context, query string, limit int, opts map[string]any) ([]contracts.MemoryHit, error) {
	if limit <= 0 {
		limit = k.cfg.Retrieval.TopKFinal
	}
	if limit <= 0 {
		limit = 8
	}

	// 当前发言场合（决定可知道/可引用）。
	audience := visibility.Audience{}
	if opts != nil {
		if v, ok := opts[AudienceOptKey]; ok {
			if a, ok := v.(visibility.Audience); ok {
				audience = a
			}
		}
	}
	if audience.SessionID == "" && !audience.IsGroup {
		// 兜底：从 context 里取场合（记忆召回链路上多层按 context 传）。
		if a, ok := visibility.AudienceFrom(ctx); ok {
			audience = a
		}
	}

	topKParagraphs := k.cfg.Retrieval.TopKParagraphs
	if topKParagraphs <= 0 {
		topKParagraphs = 10
	}

	// 1. 向量检索
	var vectorHits []retrieval.RankedItem
	if k.embed != nil {
		emb, err := k.embed.Encode(ctx, query)
		if err == nil {
			hits, err := k.pools.Paragraph.Search(emb, topKParagraphs, nil)
			if err == nil {
				for _, h := range hits {
					vectorHits = append(vectorHits, retrieval.RankedItem{
						ID:    h.ID,
						Score: h.Score,
					})
				}
			}
		}
	}

	// 2. BM25/FTS 稀疏检索
	ftsHits := k.metadata.SearchFTS(query, topKParagraphs, nil)
	sparseHits := make([]retrieval.RankedItem, 0, len(ftsHits))
	for _, h := range ftsHits {
		sparseHits = append(sparseHits, retrieval.RankedItem{
			ID:    h.Hash,
			Score: h.Score,
		})
	}

	// 3. RRF 融合
	vectorWeight := k.cfg.Retrieval.Alpha
	if vectorWeight <= 0 {
		vectorWeight = 0.7
	}
	sparseWeight := 1.0 - vectorWeight
	if len(sparseHits) == 0 {
		sparseWeight = 0
		vectorWeight = 1.0
	}
	if len(vectorHits) == 0 {
		vectorWeight = 0
		sparseWeight = 1.0
	}

	fused := retrieval.FuseRRF(
		[][]retrieval.RankedItem{vectorHits, sparseHits},
		[]float64{vectorWeight, sparseWeight},
		60,
	)

	// 4. 阈值过滤
	thresholdCfg := retrieval.ThresholdConfig{
		Method:        retrieval.ThresholdAdaptive,
		MinThreshold:  k.cfg.Threshold.MinThreshold,
		MaxThreshold:  k.cfg.Threshold.MaxThreshold,
		Percentile:    float64(k.cfg.Threshold.Percentile),
		StdMultiplier: 1.5,
		MinResults:    k.cfg.Threshold.MinResults,
	}
	if thresholdCfg.MinThreshold <= 0 {
		thresholdCfg.MinThreshold = 0.2
	}
	if thresholdCfg.MaxThreshold <= 0 {
		thresholdCfg.MaxThreshold = 0.9
	}
	if thresholdCfg.Percentile <= 0 {
		thresholdCfg.Percentile = 60
	}
	if thresholdCfg.MinResults <= 0 {
		thresholdCfg.MinResults = 1
	}

	filtered := retrieval.FilterByThreshold(fused, thresholdCfg)

	// 5. 构建 MemoryHit
	//
	// 先按可见域标注“能不能说”，再决定放不放进来：
	//   - Recall=false（agent 不该知道）→ 直接丢弃；
	//   - Recall=true 且 Quotable=true  → 正常注入；
	//   - Recall=true 且 Quotable=false → 仍然注入，但标记为不可引用。
	//
	// 第三种情况是“不失忆”的关键：agent 心里知道这件事，
	// 于是它能在群里做出“我知道，但我们私下聊过”的得体回应，
	// 而不是矢口否认显得失忆。
	hits := make([]contracts.MemoryHit, 0, len(filtered))
	paragraphMap := k.metadata.GetParagraphsByHashes(extractIDs(filtered))
	for _, item := range filtered {
		p, ok := paragraphMap[item.ID]
		if !ok {
			continue
		}
		scopeRaw := getStringFromMetadata(p.Metadata, visibilityMetadataScopeKey)
		scope := visibility.ParseScope(scopeRaw, visibility.ScopeSession)
		sessionID := getStringFromMetadata(p.Metadata, "session_id")
		access := visibility.AccessOf(scope, sessionID, audience)
		if !access.Recall {
			continue
		}
		hits = append(hits, contracts.MemoryHit{
			ID:        p.Hash,
			Content:   p.Content,
			Score:     item.Score,
			Source:    "fusion",
			SessionID: sessionID,
			Scope:     string(scope),
			Quotable:  access.Quotable,
			Metadata: map[string]any{
				"source":     p.Source,
				"word_count": p.WordCount,
				"created_at": p.CreatedAt,
			},
		})
	}

	// 6. 管理端等场景可显式关闭可见域处理。
	if opts != nil {
		if v, ok := opts[NoAudienceOptKey].(bool); ok && v {
			for i := range hits {
				hits[i].Quotable = true
			}
		}
	}

	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// visibilityMetadataScopeKey 是段落元数据里存放可见域的键。
const visibilityMetadataScopeKey = "visibility_scope"

// AudienceOptKey 是 Search opts 里传递当前场合的键（值为 visibility.Audience）。
const AudienceOptKey = "_visibility_audience"

// NoAudienceOptKey 为真表示调用方明确要求“不做可见域处理”（仅限管理端）。
const NoAudienceOptKey = "_visibility_no_filter"

// Stats 返回记忆统计信息，对应 contracts.MemoryStore.Stats。
func (k *Kernel) Stats(ctx context.Context) (map[string]any, error) {
	return map[string]any{
		"paragraphs":            k.metadata.CountParagraphs(),
		"relations":             k.metadata.CountRelations(),
		"episodes":              k.metadata.CountEpisodes(),
		"profiles":              k.metadata.CountProfiles(),
		"graph_nodes":           k.graph.NumNodes(),
		"graph_edges":           k.graph.NumEdges(),
		"vector_paragraph_size": k.pools.Paragraph.Size(),
		"vector_graph_size":     k.pools.Graph.Size(),
		"fts_mode":              k.metadata.FTSMode(),
	}, nil
}

// ===== Admin 方法 =====

// ListParagraphs 分页列出段落。
func (k *Kernel) ListParagraphs(offset, limit int) ([]store.Paragraph, int64, error) {
	return k.metadata.ListParagraphs(offset, limit)
}

// DeleteParagraph 删除段落。
func (k *Kernel) DeleteParagraph(hash string) error {
	if err := k.metadata.DeleteParagraph(hash); err != nil {
		return err
	}
	k.pools.Paragraph.Delete(hash)
	return nil
}

// RebuildVectors 重建所有段落向量。
func (k *Kernel) RebuildVectors(ctx context.Context) error {
	if k.embed == nil {
		return fmt.Errorf("嵌入管理器不可用")
	}

	paragraphs, _, err := k.metadata.ListParagraphs(0, 100000)
	if err != nil {
		return fmt.Errorf("列出段落失败: %w", err)
	}

	rebuilt := 0
	for _, p := range paragraphs {
		if p.IsDeleted != 0 {
			continue
		}
		emb, err := k.embed.Encode(ctx, p.Content)
		if err != nil {
			log.Warnf("重建向量失败 (hash=%s): %v", p.Hash[:8], err)
			continue
		}
		if err := k.pools.Paragraph.Add(p.Hash, emb); err != nil {
			log.Warnf("写入向量失败 (hash=%s): %v", p.Hash[:8], err)
			continue
		}
		rebuilt++
	}

	log.Infof("向量重建完成: %d/%d", rebuilt, len(paragraphs))
	return nil
}

// ExportBundle 导出记忆数据包。
//
// 往返保真：导出的是**全部**段落（含软删除的），并原样保留
// is_deleted / deleted_at / metadata JSON / 时间戳。
//
// 为什么不能用 ListParagraphs：它是面向用户的活跃视图（过滤软删除），
// 用它导出会导致「导出→清库→导入」把已删除的记忆复活，
// 也丢掉了 deleted_at 这类审计信息。
func (k *Kernel) ExportBundle() ([]byte, error) {
	paragraphs, err := k.metadata.AllParagraphsForExport()
	if err != nil {
		return nil, fmt.Errorf("导出段落失败: %w", err)
	}

	bundle := map[string]any{
		"version":     1,
		"exported_at": time.Now().Unix(),
		"paragraphs":  paragraphs,
		"relations":   k.graph.AllRelations(),
	}

	data, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("序列化导出包失败: %w", err)
	}
	return data, nil
}

// ImportBundle 导入记忆数据包。
//
// 往返保真：段落按原样写入（保留 is_deleted / deleted_at / metadata JSON / 时间戳），
// 重复导入同一个 hash 是**幂等**的 —— 覆盖而非新增，不会产生重复行。
//
// 导入失败会返回错误（不再只记日志然后假装成功）：
// 调用方需要知道「这批记忆到底有没有真的进来」。
//
// ## 原子性：要么全进，要么全不进
//
// 之前是「逐条 ImportParagraph，第 N 条失败就 return」，
// 于是**前面 N-1 条已经落库了**，而调用方拿到的是一个 error。
// 典型后果：恢复一份备份时，第 3 条写坏了 ——
// 目标库里已经多了 1/3 的新记忆，而旧的记忆还在，
// 结果是一个「一半新一半旧」的混合状态，比完全没导入更难收拾；
// 重试导入又会因为 hash 已存在而走进「更新」分支，状态更加纠缠。
//
// 现在整个导入包在**一个数据库事务**里执行：
// 任一条失败 → 事务回滚 → 目标库保持导入前的样子，一个字节都不变。
//
// 注意：图谱（graph.Store）是**内存结构**，不在事务里；
// 所以关系先写图谱，只有段落全部落库成功后才提交事务，
// 避免「段落回滚了但图谱里多了半截关系」。
func (k *Kernel) ImportBundle(ctx context.Context, data []byte) error {
	var bundle struct {
		Version    int               `json:"version"`
		Paragraphs []store.Paragraph `json:"paragraphs"`
		Relations  []graph.Relation  `json:"relations"`
	}
	if err := json.Unmarshal(data, &bundle); err != nil {
		return fmt.Errorf("解析导入包失败: %w", err)
	}

	// 先整体校验：导入包本身不合法（比如段落缺 hash、metadata 不是合法 JSON）时，
	// 必须在动数据库**之前**就拒绝 —— 否则会出现「前面几条已经写进去了」的半截状态。
	if err := validateBundleParagraphs(bundle.Paragraphs); err != nil {
		return err
	}

	// 段落在事务里写入：任一条失败 → 全部回滚。
	if err := k.metadata.ImportParagraphs(bundle.Paragraphs); err != nil {
		return err
	}

	// 图谱是内存结构，无法参与数据库事务；放在段落落库之后写。
	for _, rel := range bundle.Relations {
		k.graph.AddRelation(rel)
	}

	log.Infof("导入完成: %d 段落, %d 关系", len(bundle.Paragraphs), len(bundle.Relations))
	return nil
}

// validateBundleParagraphs 校验导入包里的段落是否可安全写入。
//
// 校验**在写库之前**做，避免「写了一半才发现后面的数据有问题」：
//   - hash 不能为空：空 hash 会让多段落互相覆盖（主键冲突），
//     而且导出时无法区分它们；
//   - metadata 必须是合法 JSON：下游 getStringFromMetadata 用
//     json.Unmarshal 解析它，非法 JSON 会让整条 metadata 被丢弃 ——
//     包括 visibility_scope（守嘴机制的落库字段），
//     于是这条记忆的可见域退化成默认值，等于悄悄改了它的可见性。
func validateBundleParagraphs(paragraphs []store.Paragraph) error {
	for i, p := range paragraphs {
		if p.Hash == "" {
			return fmt.Errorf("导入包第 %d 条段落缺少 hash: %w", i, errInvalidBundle)
		}
		if p.Metadata != "" && !json.Valid([]byte(p.Metadata)) {
			return fmt.Errorf("导入包第 %d 条段落 (hash=%s) 的 metadata 不是合法 JSON: %w", i, p.Hash, errInvalidBundle)
		}
	}
	return nil
}

// errInvalidBundle 表示导入包内容本身不合法（不是数据库故障）。
var errInvalidBundle = errors.New("导入包内容不合法")

// SaveToFile 将导出包保存到文件。
func (k *Kernel) SaveToFile(path string) error {
	data, err := k.ExportBundle()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}
	return os.WriteFile(path, data, 0o644)
}

// LoadFromFile 从文件导入记忆包。
func (k *Kernel) LoadFromFile(ctx context.Context, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取文件失败: %w", err)
	}
	return k.ImportBundle(ctx, data)
}

// ===== 辅助函数 =====

// computeHash 计算文本 SHA256 哈希，对应 Python 版 compute_hash。
func computeHash(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

// buildSource 构建来源标识。
func buildSource(record contracts.MemoryRecord) string {
	parts := []string{record.Platform}
	if record.GroupID != "" {
		parts = append(parts, "group:"+record.GroupID)
	} else if record.UserID != "" {
		parts = append(parts, "user:"+record.UserID)
	}
	return strings.Join(parts, ":")
}

// extractEntities 简单实体提取（按空格和标点分词，取长度>=2的词）。
func extractEntities(text string) []string {
	var entities []string
	seen := make(map[string]bool)
	current := ""
	for _, c := range text {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			current += string(c)
		} else {
			if len(current) >= 2 && !seen[current] {
				seen[current] = true
				entities = append(entities, current)
			}
			current = ""
		}
	}
	if len(current) >= 2 && !seen[current] {
		entities = append(entities, current)
	}
	return entities
}

// extractIDs 从 RankedItem 列表提取 ID 列表。
func extractIDs(items []retrieval.RankedItem) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return ids
}

// getStringFromMetadataMust 从 map 形式的元数据里取字符串（ingest 阶段用）。
func getStringFromMetadataMust(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	if v, ok := meta[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// getStringFromMetadata 从 JSON 元数据字符串中提取字符串字段。
func getStringFromMetadata(metaJSON, key string) string {
	if metaJSON == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(metaJSON), &m); err != nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// Graph 返回图谱存储（供 profile 服务使用）。
func (k *Kernel) Graph() *graph.Store { return k.graph }

// Metadata 返回元数据存储（供外部访问）。
func (k *Kernel) Metadata() *store.Metadata { return k.metadata }

// Pools 返回双向量池。
func (k *Kernel) Pools() *vector.DualPools { return k.pools }

// Embedding 返回嵌入管理器。
func (k *Kernel) Embedding() *embedding.Manager { return k.embed }

// SortParagraphsByTime 按创建时间排序段落（导出用）。
func SortParagraphsByTime(paragraphs []store.Paragraph) {
	sort.Slice(paragraphs, func(i, j int) bool {
		return paragraphs[i].CreatedAt < paragraphs[j].CreatedAt
	})
}
