// Package graph 实现知识图谱存储：实体、关系与 PageRank 计算。
//
// 对应 Python 版 A_memorix/core/storage/graph_store.py 的 GraphStore：
//   - 实体节点与关系三元组（subject, predicate, object）；
//   - 邻接矩阵上的 Personalized PageRank 迭代；
//   - 实体枢纽扩展（entity-pivot）用于关系检索。
package graph

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
)

// Relation 是一条知识三元组，对应 Python 版 relations 表。
type Relation struct {
	Hash       string
	Subject    string
	Predicate  string
	Object     string
	Confidence float64
	Source     string
	Metadata   map[string]any
}

// Store 是知识图谱存储，对应 Python 版 GraphStore。
type Store struct {
	mu           sync.RWMutex
	nodes        map[string]bool           // 规范化节点名集合
	nodeOriginal map[string]string         // 规范化 -> 原始名
	relations    map[string]Relation       // hash -> relation
	adjacency    map[string]map[string]int // 规范化节点 -> 邻居 -> 边数
	dirty        bool
}

// NewStore 创建空的图谱存储。
func NewStore() *Store {
	return &Store{
		nodes:        make(map[string]bool),
		nodeOriginal: make(map[string]string),
		relations:    make(map[string]Relation),
		adjacency:    make(map[string]map[string]int),
	}
}

// Canonicalize 规范化节点名，对应 Python 版 _canonicalize。
func Canonicalize(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// AddRelation 添加一条关系。
//
// 幂等：同一 hash 重复添加**不会**产生重复关系，也不会把边权叠加。
//
// 为什么必须这样做：
//   - 邻接表里的计数是 PageRank 转移矩阵的**权重**。
//     之前无条件 `s.adjacency[subj][obj]++`，于是同一条关系被导入两次
//     （记忆导入是幂等的，图谱导入也应该是），权重就从 1 变成 2 ——
//     重复导入会让图谱排序慢慢失真。
//   - 同一 hash 换成**不同的三元组**时，relations 里的旧关系被覆盖，
//     但邻接结构里旧边仍然残留 —— 图谱里出现了一条根本不存在的边
//     （GetNeighbors 还能查到，PageRank 也照着它算）。
//
// 所以这里分三种情况：
//   - hash 不存在：正常新增；
//   - hash 已存在且三元组相同：只覆盖关系记录，**不动**邻接（幂等）；
//   - hash 已存在但三元组不同：先撤销旧边的邻接贡献，再加入新边。
func (s *Store) AddRelation(rel Relation) {
	s.mu.Lock()
	defer s.mu.Unlock()

	subjCanon := Canonicalize(rel.Subject)
	objCanon := Canonicalize(rel.Object)

	// 同一 hash 已存在：先判断是不是同一条关系。
	if old, exists := s.relations[rel.Hash]; exists {
		oldSubj := Canonicalize(old.Subject)
		oldObj := Canonicalize(old.Object)
		if oldSubj == subjCanon && oldObj == objCanon {
			// 同一条关系重复添加：只更新关系记录（例如置信度变了），
			// 邻接**不能**动 —— 动了就会叠加边权。
			s.relations[rel.Hash] = rel
			s.dirty = true
			return
		}
		// 三元组变了：撤销旧边的邻接贡献，否则旧边会残留在图里。
		s.removeAdjacencyEdge(oldSubj, oldObj)
	}

	if subjCanon != "" {
		s.nodes[subjCanon] = true
		if _, ok := s.nodeOriginal[subjCanon]; !ok {
			s.nodeOriginal[subjCanon] = rel.Subject
		}
	}
	if objCanon != "" {
		s.nodes[objCanon] = true
		if _, ok := s.nodeOriginal[objCanon]; !ok {
			s.nodeOriginal[objCanon] = rel.Object
		}
	}
	s.relations[rel.Hash] = rel

	// 构建无向邻接（PageRank 使用）
	if subjCanon != "" && objCanon != "" {
		if s.adjacency[subjCanon] == nil {
			s.adjacency[subjCanon] = make(map[string]int)
		}
		s.adjacency[subjCanon][objCanon]++
		if s.adjacency[objCanon] == nil {
			s.adjacency[objCanon] = make(map[string]int)
		}
		s.adjacency[objCanon][subjCanon]++
	}
	s.dirty = true
}

// removeAdjacencyEdge 撤销一条边在邻接结构里的贡献（双向各减 1）。
//
// 调用方必须已持有 s.mu 写锁。
func (s *Store) removeAdjacencyEdge(a, b string) {
	if a == "" || b == "" {
		return
	}
	s.decrementNeighbor(a, b)
	s.decrementNeighbor(b, a)
}

// decrementNeighbor 把 node→neighbor 的边计数减 1（减到 0 就删掉）。
//
// 调用方必须已持有 s.mu 写锁。
func (s *Store) decrementNeighbor(node, neighbor string) {
	neighbors := s.adjacency[node]
	if neighbors == nil {
		return
	}
	count, ok := neighbors[neighbor]
	if !ok {
		return
	}
	if count <= 1 {
		delete(neighbors, neighbor)
	} else {
		neighbors[neighbor] = count - 1
	}
	if len(neighbors) == 0 {
		delete(s.adjacency, node)
	}
}

// RemoveRelation 删除一条关系。
func (s *Store) RemoveRelation(hash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.relations[hash]; !ok {
		return false
	}
	delete(s.relations, hash)
	// 重建邻接（简单实现，大图应增量维护）
	s.rebuildAdjacency()
	s.dirty = true
	return true
}

func (s *Store) rebuildAdjacency() {
	s.adjacency = make(map[string]map[string]int)
	for _, rel := range s.relations {
		subj := Canonicalize(rel.Subject)
		obj := Canonicalize(rel.Object)
		if subj == "" || obj == "" {
			continue
		}
		if s.adjacency[subj] == nil {
			s.adjacency[subj] = make(map[string]int)
		}
		s.adjacency[subj][obj]++
		if s.adjacency[obj] == nil {
			s.adjacency[obj] = make(map[string]int)
		}
		s.adjacency[obj][subj]++
	}
}

// NumNodes 返回节点数量。
func (s *Store) NumNodes() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.nodes)
}

// NumEdges 返回关系数量。
func (s *Store) NumEdges() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.relations)
}

// GetRelationsBySubject 返回以 subject 为主语的关系。
func (s *Store) GetRelationsBySubject(subject string) []Relation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	canon := Canonicalize(subject)
	out := make([]Relation, 0)
	for _, rel := range s.relations {
		if Canonicalize(rel.Subject) == canon {
			out = append(out, rel)
		}
	}
	return out
}

// GetRelationsByObject 返回以 object 为宾语的关系。
func (s *Store) GetRelationsByObject(object string) []Relation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	canon := Canonicalize(object)
	out := make([]Relation, 0)
	for _, rel := range s.relations {
		if Canonicalize(rel.Object) == canon {
			out = append(out, rel)
		}
	}
	return out
}

// GetNeighbors 返回节点的邻居。
func (s *Store) GetNeighbors(node string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	canon := Canonicalize(node)
	neighbors := s.adjacency[canon]
	out := make([]string, 0, len(neighbors))
	for n := range neighbors {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// AllNodes 返回所有节点（规范化名）。
func (s *Store) AllNodes() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.nodes))
	for n := range s.nodes {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// AllRelations 返回所有关系。
func (s *Store) AllRelations() []Relation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Relation, 0, len(s.relations))
	for _, rel := range s.relations {
		out = append(out, rel)
	}
	return out
}

// PageRankConfig 是 PageRank 计算配置，对应 Python 版 PageRankConfig。
type PageRankConfig struct {
	Alpha     float64 // 阻尼系数
	MaxIter   int     // 最大迭代次数
	Tol       float64 // 收敛阈值
	Normalize bool    // 是否归一化结果
	MinIter   int     // 最小迭代次数
}

// DefaultPageRankConfig 返回默认配置。
func DefaultPageRankConfig() PageRankConfig {
	return PageRankConfig{
		Alpha:     0.85,
		MaxIter:   100,
		Tol:       1e-6,
		Normalize: true,
		MinIter:   20,
	}
}

// ComputePageRank 计算 Personalized PageRank。
//
// 对应 Python 版 GraphStore.compute_pagerank：
//   - 构建行归一化转移矩阵 M = adj^T @ D_inv；
//   - p_new = alpha * M * p + (1-alpha) * personalization；
//   - 处理 dangling 节点（出度为 0）；
//   - L1 范数收敛检测。
func (s *Store) ComputePageRank(personalization map[string]float64, cfg PageRankConfig) map[string]float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(s.nodes) == 0 {
		return map[string]float64{}
	}

	n := len(s.nodes)
	nodeList := make([]string, 0, n)
	nodeIdx := make(map[string]int, n)
	for node := range s.nodes {
		nodeIdx[node] = len(nodeList)
		nodeList = append(nodeList, node)
	}
	// 稳定排序节点列表以保证可复现
	sort.Strings(nodeList)
	for i, node := range nodeList {
		nodeIdx[node] = i
	}

	// 初始化个性化向量
	p := make([]float64, n)
	if personalization == nil || len(personalization) == 0 {
		// 均匀分布
		uniform := 1.0 / float64(n)
		for i := range p {
			p[i] = uniform
		}
	} else {
		for node, weight := range personalization {
			canon := Canonicalize(node)
			if idx, ok := nodeIdx[canon]; ok && weight > 0 && !math.IsNaN(weight) && !math.IsInf(weight, 0) {
				p[idx] += weight
			}
		}
		sum := 0.0
		for _, v := range p {
			sum += v
		}
		if sum == 0 {
			uniform := 1.0 / float64(n)
			for i := range p {
				p[i] = uniform
			}
		} else {
			for i := range p {
				p[i] /= sum
			}
		}
	}

	pOrig := make([]float64, n)
	copy(pOrig, p)

	// 出度
	outDegree := make([]float64, n)
	for node, idx := range nodeIdx {
		neighbors := s.adjacency[node]
		total := 0
		for _, count := range neighbors {
			total += count
		}
		outDegree[idx] = float64(total)
	}

	// 迭代
	alpha := cfg.Alpha
	if alpha <= 0 || alpha >= 1 {
		alpha = 0.85
	}
	maxIter := cfg.MaxIter
	if maxIter <= 0 {
		maxIter = 100
	}
	tol := cfg.Tol
	if tol <= 0 {
		tol = 1e-6
	}
	minIter := cfg.MinIter
	if minIter < 0 || minIter >= maxIter {
		minIter = 0
	}

	for iter := 0; iter < maxIter; iter++ {
		pNew := make([]float64, n)
		// p_new[j] = sum over i: alpha * (adj[i][j]/outDegree[i]) * p[i]
		for node, idx := range nodeIdx {
			if outDegree[idx] == 0 {
				continue
			}
			neighbors := s.adjacency[node]
			weight := p[idx] / outDegree[idx]
			for neighbor, count := range neighbors {
				nIdx := nodeIdx[neighbor]
				pNew[nIdx] += alpha * weight * float64(count)
			}
		}
		// 个性化项
		for i := range pNew {
			pNew[i] += (1 - alpha) * pOrig[i]
		}
		// dangling 补偿
		currentSum := 0.0
		for _, v := range pNew {
			currentSum += v
		}
		if currentSum < 1.0 {
			deficit := 1.0 - currentSum
			for i := range pNew {
				pNew[i] += deficit * pOrig[i]
			}
		}
		// 收敛检测
		diff := 0.0
		for i := range p {
			diff += math.Abs(pNew[i] - p[i])
		}
		copy(p, pNew)
		if iter >= minIter && diff < tol {
			break
		}
	}

	// 归一化
	if cfg.Normalize {
		total := 0.0
		for _, v := range p {
			total += v
		}
		if total > 0 {
			for i := range p {
				p[i] /= total
			}
		}
	}

	result := make(map[string]float64, n)
	for i, node := range nodeList {
		result[node] = p[i]
	}
	return result
}

// RankNodes 对 PageRank 结果排序，返回 top_k。
func RankNodes(scores map[string]float64, topK int, minScore float64) []NodeScore {
	filtered := make([]NodeScore, 0, len(scores))
	for node, score := range scores {
		if score >= minScore {
			filtered = append(filtered, NodeScore{Node: node, Score: score})
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Score == filtered[j].Score {
			return filtered[i].Node < filtered[j].Node
		}
		return filtered[i].Score > filtered[j].Score
	})
	if topK > 0 && len(filtered) > topK {
		filtered = filtered[:topK]
	}
	return filtered
}

// NodeScore 是一个节点的 PageRank 分数。
type NodeScore struct {
	Node  string
	Score float64
}

// ExtractEntitiesFromQuery 从查询中匹配图中已有的实体。
//
// 对应 Python 版 PersonalizedPageRank._extract_entities_from_query，
// 使用子串匹配（简化版 Aho-Corasick）。
func (s *Store) ExtractEntitiesFromQuery(query string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	queryLower := strings.ToLower(query)
	matched := make(map[string]bool)
	for node := range s.nodes {
		if node != "" && strings.Contains(queryLower, node) {
			original := s.nodeOriginal[node]
			if original == "" {
				original = node
			}
			matched[original] = true
		}
	}
	out := make([]string, 0, len(matched))
	for name := range matched {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// String 返回图谱摘要。
func (s *Store) String() string {
	return fmt.Sprintf("GraphStore(nodes=%d, edges=%d)", s.NumNodes(), s.NumEdges())
}
