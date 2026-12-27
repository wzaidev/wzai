// Package vector 的索引实现。
//
// 对应 Python 版 A_memorix/core/storage/vector_store.py 的 VectorStore：
//   - int8 标量量化存储，减少内存占用；
//   - 暴力扫描做最近邻检索（与 Python 版 fallback IndexFlatIP 行为一致）；
//   - 双向量池：段落池与图池（关系/实体），支持独立检索或交叉扩展。
package vector

import (
	"fmt"
	"math"
	"sort"
	"sync"
)

// Hit 是一次向量检索命中。
type Hit struct {
	ID    string
	Score float64
}

// Index 是内存中的 int8 量化向量索引。
//
// Python 版使用 Faiss IndexScalarQuantizer；Go 版因为没有 CGO，采用量化后
// 顺序扫描并反量化近似点积。对于记忆规模（通常 &lt; 100k 条）足够高效。
type Index struct {
	mu         sync.RWMutex
	dimension  int
	vectors    map[string]Quantized
	rawVectors map[string][]float32 // 保留原始归一化向量，用于精确相似度
	deleted    map[string]bool
}

// NewIndex 创建指定维度的向量索引。
func NewIndex(dimension int) (*Index, error) {
	if dimension <= 0 {
		return nil, fmt.Errorf("向量维度必须大于 0: %d", dimension)
	}
	return &Index{
		dimension:  dimension,
		vectors:    make(map[string]Quantized),
		rawVectors: make(map[string][]float32),
		deleted:    make(map[string]bool),
	}, nil
}

// Dimension 返回向量维度。
func (idx *Index) Dimension() int { return idx.dimension }

// Add 添加或覆盖一条向量。
//
// 向量会被 L2 归一化后同时保存原始形式和 int8 量化形式。
func (idx *Index) Add(id string, vector []float32) error {
	if id == "" {
		return fmt.Errorf("向量 ID 不能为空")
	}
	if len(vector) != idx.dimension {
		return fmt.Errorf("向量维度不匹配: 期望 %d 实际 %d", idx.dimension, len(vector))
	}
	normalized := Normalize(vector)
	quantized, err := QuantizeInt8(normalized)
	if err != nil {
		return err
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.vectors[id] = quantized
	idx.rawVectors[id] = normalized
	delete(idx.deleted, id)
	return nil
}

// Delete 软删除一条向量。
func (idx *Index) Delete(id string) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if _, ok := idx.vectors[id]; !ok {
		return false
	}
	delete(idx.vectors, id)
	delete(idx.rawVectors, id)
	idx.deleted[id] = true
	return true
}

// Contains 判断向量是否存在（未被删除）。
func (idx *Index) Contains(id string) bool {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	_, ok := idx.vectors[id]
	return ok
}

// Size 返回当前活跃向量数量。
func (idx *Index) Size() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.vectors)
}

// Search 检索与查询向量最相似的 k 条向量。
//
// 返回结果按分数降序排列。allowedIDs 非空时只在该集合内检索。
func (idx *Index) Search(query []float32, k int, allowedIDs map[string]bool) ([]Hit, error) {
	if len(query) != idx.dimension {
		return nil, fmt.Errorf("查询向量维度不匹配: 期望 %d 实际 %d", idx.dimension, len(query))
	}
	if k <= 0 {
		k = 10
	}
	queryNorm := Normalize(query)

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	hits := make([]Hit, 0, len(idx.vectors))
	for id, raw := range idx.rawVectors {
		if allowedIDs != nil && !allowedIDs[id] {
			continue
		}
		score, err := Cosine(queryNorm, raw)
		if err != nil {
			continue
		}
		hits = append(hits, Hit{ID: id, Score: score})
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score == hits[j].Score {
			return hits[i].ID < hits[j].ID
		}
		return hits[i].Score > hits[j].Score
	})

	if len(hits) > k {
		hits = hits[:k]
	}
	return hits, nil
}

// AllIDs 返回当前所有活跃向量 ID。
func (idx *Index) AllIDs() []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	ids := make([]string, 0, len(idx.vectors))
	for id := range idx.vectors {
		ids = append(ids, id)
	}
	return ids
}

// DualPools 是双向量池，对应 Python 版 VectorPoolsConfig.mode == "dual"。
//
// 段落池存储记忆正文向量，图池存储关系/实体向量，两条路径可独立检索并交叉扩展。
type DualPools struct {
	Paragraph *Index
	Graph     *Index
}

// NewDualPools 创建双向量池。
func NewDualPools(dimension int) (*DualPools, error) {
	para, err := NewIndex(dimension)
	if err != nil {
		return nil, fmt.Errorf("创建段落向量池失败: %w", err)
	}
	graph, err := NewIndex(dimension)
	if err != nil {
		return nil, fmt.Errorf("创建图向量池失败: %w", err)
	}
	return &DualPools{Paragraph: para, Graph: graph}, nil
}

// QuantizationStats 返回量化前后的内存占用估算，对应 Python 版 estimate_compression_stats。
func QuantizationStats(numVectors, dimension int, quantType QuantizationType) map[string]any {
	bytesPerElement := map[QuantizationType]float64{
		QuantFloat32: 4,
		QuantInt8:    1,
	}
	bpe := bytesPerElement[quantType]
	if bpe == 0 {
		bpe = 1
	}
	originalBytes := float64(numVectors) * float64(dimension) * 4
	quantizedBytes := float64(numVectors) * float64(dimension) * bpe
	originalMB := originalBytes / 1024 / 1024
	quantizedMB := quantizedBytes / 1024 / 1024
	reduction := 0.0
	if originalBytes > 0 {
		reduction = (originalBytes - quantizedBytes) / originalBytes
	}
	return map[string]any{
		"num_vectors":       numVectors,
		"dimension":         dimension,
		"quantization_type": string(quantType),
		"original_size_mb":  math.Round(originalMB*100) / 100,
		"quantized_size_mb": math.Round(quantizedMB*100) / 100,
		"saved_mb":          math.Round((originalMB-quantizedMB)*100) / 100,
		"compression_ratio": math.Round(reduction*10000) / 100,
	}
}
