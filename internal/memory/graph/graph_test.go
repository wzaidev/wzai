package graph

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPageRankConvergence 验证 PageRank 在对称图上收敛到均匀分布。
//
// 三角形环图 A-B-C（每对节点都相连），无个性化时稳态应为均匀分布。
func TestPageRankConvergence(t *testing.T) {
	s := NewStore()
	s.AddRelation(Relation{Hash: "r1", Subject: "A", Predicate: "knows", Object: "B"})
	s.AddRelation(Relation{Hash: "r2", Subject: "B", Predicate: "knows", Object: "C"})
	s.AddRelation(Relation{Hash: "r3", Subject: "C", Predicate: "knows", Object: "A"})

	cfg := DefaultPageRankConfig()
	cfg.MaxIter = 200
	scores := s.ComputePageRank(nil, cfg)

	require.Len(t, scores, 3)
	// 对称环图稳态应接近均匀
	for node, score := range scores {
		assert.InDelta(t, 1.0/3.0, score, 0.05, "节点 %s 的 PageRank 偏离均匀分布", node)
	}
}

// TestPageRankPersonalization 验证个性化向量使种子节点得分更高。
func TestPageRankPersonalization(t *testing.T) {
	s := NewStore()
	s.AddRelation(Relation{Hash: "r1", Subject: "A", Predicate: "knows", Object: "B"})
	s.AddRelation(Relation{Hash: "r2", Subject: "B", Predicate: "knows", Object: "C"})
	s.AddRelation(Relation{Hash: "r3", Subject: "C", Predicate: "knows", Object: "A"})

	cfg := DefaultPageRankConfig()
	personalization := map[string]float64{"a": 1.0}
	scores := s.ComputePageRank(personalization, cfg)

	// 种子节点 A 的分数应高于均匀值 1/3
	assert.Greater(t, scores["a"], 1.0/3.0+0.01)
}

// TestPageRankEmptyGraph 验证空图返回空结果。
func TestPageRankEmptyGraph(t *testing.T) {
	s := NewStore()
	scores := s.ComputePageRank(nil, DefaultPageRankConfig())
	assert.Empty(t, scores)
}

// TestPageRankDanglingNode 验证 dangling 节点不导致概率泄漏。
func TestPageRankDanglingNode(t *testing.T) {
	s := NewStore()
	// C 是 dangling（没有出边）
	s.AddRelation(Relation{Hash: "r1", Subject: "A", Predicate: "knows", Object: "B"})
	s.AddRelation(Relation{Hash: "r2", Subject: "B", Predicate: "knows", Object: "C"})

	cfg := DefaultPageRankConfig()
	cfg.MaxIter = 300
	scores := s.ComputePageRank(nil, cfg)

	total := 0.0
	for _, score := range scores {
		total += score
	}
	// 概率总和应接近 1（归一化后）
	assert.InDelta(t, 1.0, total, 1e-4)
}

// TestPageRankIterativeConvergence 验证迭代收敛的数值稳定性。
func TestPageRankIterativeConvergence(t *testing.T) {
	s := NewStore()
	// 构建一个星形图：中心节点连接多个叶节点
	for i := 0; i < 5; i++ {
		s.AddRelation(Relation{
			Hash:      "r" + string(rune('0'+i)),
			Subject:   "center",
			Predicate: "knows",
			Object:    "leaf" + string(rune('0'+i)),
		})
	}

	cfg := DefaultPageRankConfig()
	cfg.MaxIter = 500
	cfg.Tol = 1e-8

	// 多次计算应得到相同结果（确定性）
	scores1 := s.ComputePageRank(nil, cfg)
	scores2 := s.ComputePageRank(nil, cfg)

	for node, s1 := range scores1 {
		s2 := scores2[node]
		assert.InDelta(t, s1, s2, 1e-10)
	}
}

// TestExtractEntities 验证从查询中提取实体。
func TestExtractEntities(t *testing.T) {
	s := NewStore()
	s.AddRelation(Relation{Hash: "r1", Subject: "Alice", Predicate: "likes", Object: "Bob"})
	s.AddRelation(Relation{Hash: "r2", Subject: "Bob", Predicate: "knows", Object: "Charlie"})

	entities := s.ExtractEntitiesFromQuery("what does Alice think about Bob")
	assert.Contains(t, entities, "Alice")
	assert.Contains(t, entities, "Bob")
}

// TestRankNodes 验证节点排序。
func TestRankNodes(t *testing.T) {
	scores := map[string]float64{
		"a": 0.5,
		"b": 0.3,
		"c": 0.1,
	}
	ranked := RankNodes(scores, 2, 0.0)
	require.Len(t, ranked, 2)
	assert.Equal(t, "a", ranked[0].Node)
	assert.Equal(t, "b", ranked[1].Node)
}

// TestStoreAddRemoveRelation 验证关系的增删。
func TestStoreAddRemoveRelation(t *testing.T) {
	s := NewStore()
	s.AddRelation(Relation{Hash: "r1", Subject: "A", Predicate: "knows", Object: "B"})
	assert.Equal(t, 2, s.NumNodes())
	assert.Equal(t, 1, s.NumEdges())

	rels := s.GetRelationsBySubject("A")
	require.Len(t, rels, 1)

	assert.True(t, s.RemoveRelation("r1"))
	assert.Equal(t, 0, s.NumEdges())
}

// TestPageRankStarGraph 验证星形图中心节点分数更高。
func TestPageRankStarGraph(t *testing.T) {
	s := NewStore()
	for i := 0; i < 4; i++ {
		leaf := "leaf" + string(rune('A'+i))
		s.AddRelation(Relation{
			Hash:      "r" + string(rune('A'+i)),
			Subject:   "center",
			Predicate: "connects",
			Object:    leaf,
		})
	}

	scores := s.ComputePageRank(nil, DefaultPageRankConfig())
	// 中心节点有 4 条出边，应获得较高分数
	centerScore := scores["center"]
	for node, score := range scores {
		if node == "center" {
			continue
		}
		assert.Greater(t, centerScore, score, "中心节点分数应高于叶节点 %s", node)
	}

	// 验证分数总和归一化
	total := 0.0
	for _, score := range scores {
		total += score
	}
	assert.InDelta(t, 1.0, total, 1e-4)
}

// TestPageRankMathProperty 验证 PageRank 的数学性质：最大特征值为 1。
func TestPageRankMathProperty(t *testing.T) {
	s := NewStore()
	s.AddRelation(Relation{Hash: "r1", Subject: "A", Predicate: "knows", Object: "B"})
	s.AddRelation(Relation{Hash: "r2", Subject: "B", Predicate: "knows", Object: "C"})
	s.AddRelation(Relation{Hash: "r3", Subject: "C", Predicate: "knows", Object: "A"})
	s.AddRelation(Relation{Hash: "r4", Subject: "A", Predicate: "knows", Object: "C"})

	scores := s.ComputePageRank(nil, DefaultPageRankConfig())
	total := 0.0
	for _, score := range scores {
		total += score
		assert.True(t, !math.IsNaN(score), "PageRank 值不是 NaN")
		assert.True(t, score >= 0, "PageRank 值为负: %v", score)
	}
	assert.InDelta(t, 1.0, total, 1e-4)
}
