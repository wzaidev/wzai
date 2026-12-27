// Package embedding 实现嵌入管理器：缓存、批量生成与降级回退。
//
// 对应 Python 版 A_memorix/core/embedding/manager.py 的 EmbeddingManager 与
// api_adapter.py 的 EmbeddingAPIAdapter：
//   - 通过 llm.Manager.Embed 生成向量；
//   - SHA256 文本缓存避免重复嵌入；
//   - 批量分片并发提交；
//   - embedding 调用失败时进入降级态，允许 metadata-only 写入。
package embedding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
)

var log = logger.Get("memory.embedding")

// Embedder 是嵌入生成能力的最小接口。
//
// internal/llm.Manager 天然满足此接口，测试中可注入 mock。
type Embedder interface {
	Embed(texts []string) ([][]float32, error)
}

// Manager 封装 Embedder 的 embedding 能力，提供缓存与批量分片。
//
// 对应 Python 版 EmbeddingManager + EmbeddingAPIAdapter。
type Manager struct {
	llm           Embedder
	cfg           config.AMemorixEmbeddingConfig
	cacheMu       sync.RWMutex
	cache         map[string][]float32 // SHA256(text) -> embedding
	cacheEnabled  bool
	batchSize     int
	maxConcurrent int
	dimension     int

	totalEncoded atomic.Int64
	cacheHits    atomic.Int64
	cacheMisses  atomic.Int64

	// 降级状态
	degradedMu     sync.RWMutex
	degraded       bool
	degradedReason string
	degradedAt     time.Time
}

// New 创建嵌入管理器。
func New(llmMgr Embedder, cfg config.AMemorixEmbeddingConfig) *Manager {
	m := &Manager{
		llm:           llmMgr,
		cfg:           cfg,
		cache:         make(map[string][]float32),
		cacheEnabled:  cfg.EnableCache,
		batchSize:     cfg.BatchSize,
		maxConcurrent: cfg.MaxConcurrent,
		dimension:     cfg.Dimension,
	}
	if m.batchSize <= 0 {
		m.batchSize = 16
	}
	if m.maxConcurrent <= 0 {
		m.maxConcurrent = 4
	}
	if m.dimension <= 0 {
		m.dimension = 1024
	}
	return m
}

// Dimension 返回嵌入维度。
func (m *Manager) Dimension() int { return m.dimension }

// Encode 生成单条文本的嵌入向量，使用缓存。
//
// 失败**一定**以错误返回，绝不返回「半个结果」：
//   - provider 报错 → 返回包裹了原始原因的 error（错误里有 cause 才能排查）；
//   - provider 返回空结果 / 维度不符的向量 → 返回 error。
//
// 为什么必须这么严格：调用方（kernel）拿到的向量会直接写进向量池。
// 一个维度不对或内容错误的向量一旦落进向量池，就会**静默污染相似度检索** ——
// 记忆照样能被搜到，却永远排在错误的位置，而且没有任何报错可查。
// 与其让错误在下游变成一个说不清的排序异常，不如在源头就拒绝。
func (m *Manager) Encode(ctx context.Context, text string) ([]float32, error) {
	if text == "" {
		return nil, fmt.Errorf("嵌入文本不能为空")
	}
	if m.llm == nil {
		// 没有 provider 时必须报错，不能在调用 m.llm.Embed 时空指针崩溃。
		return nil, fmt.Errorf("嵌入服务不可用：未配置 embedding provider")
	}

	if m.cacheEnabled {
		key := cacheKey(text)
		if cached, ok := m.getFromCache(key); ok {
			m.cacheHits.Add(1)
			return cached, nil
		}
		m.cacheMisses.Add(1)
	}

	emb, err := m.llm.Embed([]string{text})
	if err != nil {
		m.setDegraded(err.Error())
		return nil, fmt.Errorf("生成嵌入失败: %w", err)
	}
	if len(emb) == 0 || len(emb[0]) == 0 {
		m.setDegraded("嵌入模型返回空结果")
		return nil, fmt.Errorf("嵌入模型返回空结果")
	}

	vec, err := m.validateVector(emb[0])
	if err != nil {
		m.setDegraded(err.Error())
		return nil, err
	}
	m.totalEncoded.Add(1)
	m.clearDegraded()

	if m.cacheEnabled {
		key := cacheKey(text)
		m.putToCache(key, vec)
	}
	return vec, nil
}

// validateVector 校验 provider 返回的向量是否可以安全使用，
// 并返回一份**副本**。
//
// 维度必须与配置一致：维度不对的向量写不进向量池（向量池会拒绝），
// 但那时错误已经延后到别处才暴露，排查线索全丢。
// 所以在源头就拦住，并明确告诉调用方是维度问题。
//
// 为什么返回副本：provider 可能复用同一个缓冲区（很多 HTTP/SDK 客户端如此）。
// 直接把 provider 的切片交给调用方，调用方拿到的向量会被**下一次**调用改写 ——
// 而调用方（kernel）已经把它写进向量池了，于是向量池里那条记忆的向量
// 在内存里被悄悄换成了另一条文本的向量，相似度检索从此失真。
//
// NaN / Inf 会污染整个相似度计算（L2 归一化后会变成 NaN），
// 而且一旦进了缓存就会一直传染下去 —— 必须在这里挡住。
func (m *Manager) validateVector(vec []float32) ([]float32, error) {
	if len(vec) != m.dimension {
		return nil, fmt.Errorf("嵌入向量维度不匹配: 期望 %d 实际 %d", m.dimension, len(vec))
	}
	for i, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("嵌入向量包含非法值 (index=%d): %v", i, v)
		}
	}
	out := make([]float32, len(vec))
	copy(out, vec)
	return out, nil
}

// EncodeBatch 批量生成嵌入，按 batchSize 分片调用。
//
// 对应 Python 版 encode_batch。
//
// 失败**一定**以错误返回，且不返回部分结果：
//   - provider 报错 → 返回包裹了原始原因的 error；
//   - provider 返回的数量与请求数不符 → 报错；
//   - 某条向量为空 / 维度不符 / 含 NaN → 报错。
//
// 坏数据绝不会进缓存（validateVector 挡住了）：
// 缓存里的坏向量会一直传染下去，且没有任何报错可查。
// 已经成功且合法的向量则照常缓存 —— 它们本身没问题，
// 没必要因为后面某个批次失败而让调用方重新花钱算一遍。
func (m *Manager) EncodeBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if m.llm == nil {
		return nil, fmt.Errorf("嵌入服务不可用：未配置 embedding provider")
	}

	// 分离缓存命中和未命中
	uncachedTexts := make([]string, 0, len(texts))
	uncachedIndices := make([]int, 0, len(texts))
	results := make([][]float32, len(texts))

	for i, text := range texts {
		if m.cacheEnabled {
			key := cacheKey(text)
			if cached, ok := m.getFromCache(key); ok {
				m.cacheHits.Add(1)
				results[i] = cached
				continue
			}
			m.cacheMisses.Add(1)
		}
		uncachedTexts = append(uncachedTexts, text)
		uncachedIndices = append(uncachedIndices, i)
	}

	if len(uncachedTexts) == 0 {
		return results, nil
	}

	// 分批调用
	batchSize := m.batchSize
	for start := 0; start < len(uncachedTexts); start += batchSize {
		end := start + batchSize
		if end > len(uncachedTexts) {
			end = len(uncachedTexts)
		}
		batch := uncachedTexts[start:end]
		indices := uncachedIndices[start:end]

		embeddings, err := m.llm.Embed(batch)
		if err != nil {
			m.setDegraded(err.Error())
			return nil, fmt.Errorf("批量生成嵌入失败 (batch %d-%d): %w", start, end, err)
		}

		if len(embeddings) != len(batch) {
			m.setDegraded("嵌入数量不匹配")
			return nil, fmt.Errorf("嵌入数量不匹配: 期望 %d 实际 %d", len(batch), len(embeddings))
		}

		for j, emb := range embeddings {
			if len(emb) == 0 {
				m.setDegraded("嵌入为空")
				return nil, fmt.Errorf("第 %d 条文本的嵌入为空", indices[j])
			}
			vec, err := m.validateVector(emb)
			if err != nil {
				m.setDegraded(err.Error())
				return nil, fmt.Errorf("第 %d 条文本的嵌入无效: %w", indices[j], err)
			}
			results[indices[j]] = vec
			m.totalEncoded.Add(1)
			if m.cacheEnabled {
				m.putToCache(cacheKey(batch[j]), vec)
			}
		}
	}

	m.clearDegraded()
	return results, nil
}

// IsDegraded 返回 embedding 是否处于降级态。
func (m *Manager) IsDegraded() bool {
	m.degradedMu.RLock()
	defer m.degradedMu.RUnlock()
	return m.degraded
}

// DegradedReason 返回降级原因。
func (m *Manager) DegradedReason() string {
	m.degradedMu.RLock()
	defer m.degradedMu.RUnlock()
	return m.degradedReason
}

func (m *Manager) setDegraded(reason string) {
	m.degradedMu.Lock()
	defer m.degradedMu.Unlock()
	m.degraded = true
	m.degradedReason = reason
	m.degradedAt = time.Now()
}

func (m *Manager) clearDegraded() {
	m.degradedMu.Lock()
	defer m.degradedMu.Unlock()
	m.degraded = false
	m.degradedReason = ""
}

// Stats 返回统计信息。
func (m *Manager) Stats() map[string]any {
	m.cacheMu.RLock()
	cacheSize := len(m.cache)
	m.cacheMu.RUnlock()

	return map[string]any{
		"dimension":     m.dimension,
		"batch_size":    m.batchSize,
		"cache_enabled": m.cacheEnabled,
		"cache_size":    cacheSize,
		"total_encoded": m.totalEncoded.Load(),
		"cache_hits":    m.cacheHits.Load(),
		"cache_misses":  m.cacheMisses.Load(),
		"degraded":      m.IsDegraded(),
	}
}

// ClearCache 清空嵌入缓存。
func (m *Manager) ClearCache() {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	m.cache = make(map[string][]float32)
	log.Info("已清空嵌入缓存")
}

// cacheKey 生成缓存键，对应 Python 版 _get_cache_key（SHA256）。
func cacheKey(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

func (m *Manager) getFromCache(key string) ([]float32, bool) {
	m.cacheMu.RLock()
	defer m.cacheMu.RUnlock()
	vec, ok := m.cache[key]
	if ok {
		// 返回副本避免外部修改
		out := make([]float32, len(vec))
		copy(out, vec)
		return out, true
	}
	return nil, false
}

func (m *Manager) putToCache(key string, vec []float32) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	stored := make([]float32, len(vec))
	copy(stored, vec)
	m.cache[key] = stored
}
