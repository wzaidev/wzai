// Package exprvector 提供表达向量索引：基于余弦相似度的向量检索，JSON 持久化。
//
// 对应 Python 版 src/chat/replyer/expression_vector_index.py：
//   - 把表达方式（situation + style）嵌入为向量
//   - 按描述检索最相似的表达
//   - JSON 文件持久化，进程启动时加载
//
// 本包不依赖 internal/chat，独立实现向量检索逻辑。
package exprvector

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
)

// 日志器。
var log = logger.Get("expression_vector")

// VectorItem 是一条向量索引项，对应 Python 版 ExpressionVectorIndexItem。
type VectorItem struct {
	ID         int       `json:"id"`
	Situation  string    `json:"situation"`
	Style      string    `json:"style"`
	Vector     []float32 `json:"vector"`
	Count      int       `json:"count"`
	SessionID  string    `json:"session_id"`
	Checked    bool      `json:"checked"`
	ModifiedBy string    `json:"modified_by"`
}

// UpsertItem 是待写入的项，对应 Python 版 ExpressionVectorIndexUpsertItem。
type UpsertItem struct {
	ID         int
	Situation  string
	Style      string
	Count      int
	SessionID  string
	Checked    bool
	ModifiedBy string
}

// Index 是表达向量索引，对应 Python 版 ExpressionVectorIndex。
type Index struct {
	mu        sync.RWMutex
	items     map[int]*VectorItem
	path      string
	embedFunc func(text string) ([]float32, error)
}

// NewIndex 创建向量索引。
//   - path: JSON 持久化路径
//   - embedFunc: 嵌入函数（由调用方注入，避免直接依赖 llm.Manager）
func NewIndex(path string, embedFunc func(text string) ([]float32, error)) *Index {
	return &Index{
		items:     map[int]*VectorItem{},
		path:      path,
		embedFunc: embedFunc,
	}
}

// Load 从 JSON 文件加载索引。
func (i *Index) Load() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	data, err := os.ReadFile(i.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取索引文件失败: %w", err)
	}
	var items []VectorItem
	if err := json.Unmarshal(data, &items); err != nil {
		return fmt.Errorf("解析索引文件失败: %w", err)
	}
	i.items = map[int]*VectorItem{}
	for idx := range items {
		i.items[items[idx].ID] = &items[idx]
	}
	log.Infof("已加载 %d 个表达向量", len(i.items))
	return nil
}

// Save 把索引保存到 JSON 文件。
func (i *Index) Save() error {
	i.mu.RLock()
	defer i.mu.RUnlock()
	items := make([]VectorItem, 0, len(i.items))
	for _, item := range i.items {
		items = append(items, *item)
	}
	sort.Slice(items, func(a, b int) bool { return items[a].ID < items[b].ID })
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化索引失败: %w", err)
	}
	return os.WriteFile(i.path, data, 0o644)
}

// Upsert 批量写入或更新表达向量，对应 Python 版 upsert_expressions。
func (i *Index) Upsert(items []UpsertItem) error {
	for _, item := range items {
		text := item.Situation + " " + item.Style
		vec, err := i.embedFunc(text)
		if err != nil {
			log.Warnf("嵌入表达向量失败: id=%d error=%v", item.ID, err)
			continue
		}
		i.mu.Lock()
		i.items[item.ID] = &VectorItem{
			ID:         item.ID,
			Situation:  item.Situation,
			Style:      item.Style,
			Vector:     vec,
			Count:      item.Count,
			SessionID:  item.SessionID,
			Checked:    item.Checked,
			ModifiedBy: item.ModifiedBy,
		}
		i.mu.Unlock()
	}
	return i.Save()
}

// SearchHit 是一次检索的命中。
type SearchHit struct {
	Item  *VectorItem
	Score float64
}

// Search 按描述检索最相似的表达，对应 Python 版 search_expressions。
func (i *Index) Search(description string, limit int, candidatePoolSize int) []SearchHit {
	if i.embedFunc == nil {
		return nil
	}
	queryVec, err := i.embedFunc(description)
	if err != nil {
		log.Warnf("嵌入查询向量失败: %v", err)
		return nil
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	if len(i.items) == 0 {
		return nil
	}
	hits := make([]SearchHit, 0, len(i.items))
	for _, item := range i.items {
		if len(item.Vector) == 0 {
			continue
		}
		score := CosineSimilarity(queryVec, item.Vector)
		hits = append(hits, SearchHit{Item: item, Score: score})
	}
	// 按 score 降序排序。
	sort.Slice(hits, func(a, b int) bool { return hits[a].Score > hits[b].Score })
	// 候选池：先取前 candidatePoolSize 个，再随机采样 limit 个。
	if candidatePoolSize > 0 && len(hits) > candidatePoolSize {
		hits = hits[:candidatePoolSize]
	}
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// Count 返回索引项数量。
func (i *Index) Count() int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return len(i.items)
}

// CosineSimilarity 计算两个向量的余弦相似度。
func CosineSimilarity(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		af := float64(a[i])
		bf := float64(b[i])
		dot += af * bf
		normA += af * af
		normB += bf * bf
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

// Delete 按 ID 删除。
func (i *Index) Delete(id int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.items, id)
}

// List 返回全部索引项（排序）。
func (i *Index) List() []VectorItem {
	i.mu.RLock()
	defer i.mu.RUnlock()
	out := make([]VectorItem, 0, len(i.items))
	for _, item := range i.items {
		out = append(out, *item)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}
