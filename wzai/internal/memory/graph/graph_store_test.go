package graph

// 图谱存储的幂等性与并发安全回归测试（graph.go）。
//
// 覆盖两个曾经真实存在的缺陷：
//   - AddRelation 对同一 hash 重复添加时**无条件**累加邻接边计数，
//     于是「同一条关系被导入两次」会把边权从 1 变成 2 ——
//     边权是 PageRank 转移矩阵里的权重，关系一重复，排序就被扭曲；
//   - 同一 hash 换成**不同的三元组**时，relations 里的旧关系被覆盖，
//     但邻接结构里旧边仍然残留 —— 图谱里出现了一条根本不存在的边。
//
// 并发部分覆盖：多写者同时 AddRelation、多读者同时查询时，
// 不能有数据竞争（-race），也不能丢关系（最终关系数必须精确）。

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAddEntityIsIdempotent 验证重复添加同一实体/同一关系**不会产生重复**，
// 且实体的属性是**合并**而不是被替换。
func TestAddEntityIsIdempotent(t *testing.T) {
	t.Run("同一实体出现在多条关系里：节点不重复、属性合并", func(t *testing.T) {
		s := NewStore()
		s.AddRelation(Relation{Hash: "r1", Subject: "Alice", Predicate: "knows", Object: "Bob"})
		s.AddRelation(Relation{Hash: "r2", Subject: "Alice", Predicate: "likes", Object: "Carol"})

		assert.Equal(t, 3, s.NumNodes(),
			"Alice 出现在两条关系里，节点数不应被重复计（应为 Alice/Bob/Carol）")
		assert.Equal(t, 2, s.NumEdges(), "两条不同的关系应各计一次")

		// 属性合并：Alice 的两条关系都还在 —— 后一次添加不能把先前的属性覆盖掉。
		rels := s.GetRelationsBySubject("Alice")
		require.Len(t, rels, 2, "实体的关系属性应合并，不应被后一次添加覆盖")

		// 两个邻居都在（邻接也没丢）。
		assert.ElementsMatch(t, []string{"bob", "carol"}, s.GetNeighbors("Alice"),
			"实体的邻居应合并，不应被替换")

		// 原始名保留：第一次见到的写法不被后来的写法替换。
		// 用公开 API 验证：ExtractEntitiesFromQuery 返回的是**原始名**。
		origins := s.ExtractEntitiesFromQuery("Alice")
		assert.Contains(t, origins, "Alice", "实体的原始名应保留")
	})

	t.Run("大小写不同的同一实体：仍是同一个节点", func(t *testing.T) {
		s := NewStore()
		s.AddRelation(Relation{Hash: "r1", Subject: "Alice", Predicate: "knows", Object: "Bob"})
		s.AddRelation(Relation{Hash: "r2", Subject: "ALICE", Predicate: "likes", Object: "Carol"})

		assert.Equal(t, 3, s.NumNodes(),
			"Alice 与 ALICE 应归一化成同一个节点，节点数不应翻倍")
		assert.Equal(t, 2, s.NumEdges())

		// 原始名保留第一次见到的写法，不被后来的大写替换。
		origins := s.ExtractEntitiesFromQuery("ALICE")
		assert.Contains(t, origins, "Alice", "原始名应保留第一次见到的写法，不应被替换")
	})

	t.Run("同一条关系重复添加：边数与边权都不变", func(t *testing.T) {
		s := NewStore()
		rel := Relation{Hash: "r1", Subject: "Alice", Predicate: "knows", Object: "Bob"}

		s.AddRelation(rel)
		s.AddRelation(rel)
		s.AddRelation(rel)

		assert.Equal(t, 2, s.NumNodes(), "重复添加不应产生新节点")
		assert.Equal(t, 1, s.NumEdges(), "同一条关系重复添加，边数必须仍为 1")

		// 边权必须仍为 1：重复添加同一条关系不应该把权重叠加。
		// （边权是 PageRank 转移矩阵的权重，叠加会让排序失真。）
		assert.Equal(t, 1, s.adjacency["alice"]["bob"],
			"同一条关系重复添加后边权不应被叠加（应为 1）")
		assert.Equal(t, 1, s.adjacency["bob"]["alice"],
			"反向边权同样不应被叠加")

		// 邻居不应出现重复项。
		assert.Equal(t, []string{"bob"}, s.GetNeighbors("Alice"))
	})

	t.Run("同一 hash 换成不同三元组：旧边不应残留", func(t *testing.T) {
		s := NewStore()
		s.AddRelation(Relation{Hash: "r1", Subject: "Alice", Predicate: "knows", Object: "Bob"})
		s.AddRelation(Relation{Hash: "r1", Subject: "Carol", Predicate: "knows", Object: "Dave"})

		assert.Equal(t, 1, s.NumEdges(), "同一 hash 仍然只有一条关系")
		require.Len(t, s.AllRelations(), 1)
		assert.Equal(t, "Carol", s.AllRelations()[0].Subject, "关系应被新三元组覆盖")

		// 旧边必须被撤掉：Alice 与 Bob 之间已经没有任何关系了。
		assert.Empty(t, s.GetNeighbors("Alice"),
			"旧三元组的边不应残留（Alice 与 Bob 已无关系）")
		assert.Empty(t, s.GetNeighbors("Bob"),
			"旧三元组的边不应残留（Bob 与 Alice 已无关系）")
		assert.Equal(t, []string{"dave"}, s.GetNeighbors("Carol"))
	})
}

// TestGraphRelationsSurviveConcurrentAccess 验证并发写入与查询
// 既没有数据竞争（由 -race 保证），也不会丢关系。
//
// 场景：多个写者同时 AddRelation，多个读者同时查询图谱。
// 断言最终关系数**精确**等于写者写入的关系总数 —— 少一条就是丢关系。
func TestGraphRelationsSurviveConcurrentAccess(t *testing.T) {
	const (
		writers       = 8
		relsPerWriter = 40
		readers       = 4
	)

	s := NewStore()

	var writerWG sync.WaitGroup
	var readerWG sync.WaitGroup
	stop := make(chan struct{})

	// 写者：各自写入一批**互不相同**的关系；
	// 另外所有人都写同一条「共享关系」，用来验证并发下的幂等性。
	shared := Relation{Hash: "shared", Subject: "Shared", Predicate: "knows", Object: "Hub"}
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(w int) {
			defer writerWG.Done()
			s.AddRelation(shared)
			for i := 0; i < relsPerWriter; i++ {
				s.AddRelation(Relation{
					Hash:      fmt.Sprintf("r-%d-%d", w, i),
					Subject:   fmt.Sprintf("subject-%d", w),
					Predicate: "knows",
					Object:    fmt.Sprintf("object-%d", i%7),
					Metadata:  map[string]any{"writer": w, "index": i},
				})
			}
		}(w)
	}

	// 读者：持续查询，与写者并发进行。
	for r := 0; r < readers; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = s.AllRelations()
				_ = s.AllNodes()
				_ = s.NumNodes()
				_ = s.NumEdges()
				_ = s.GetNeighbors("subject-0")
				_ = s.GetRelationsBySubject("subject-0")
				_ = s.GetRelationsByObject("object-0")
				_ = s.ComputePageRank(nil, DefaultPageRankConfig())
				_ = s.ExtractEntitiesFromQuery("subject-0 object-0")
			}
		}()
	}

	writerWG.Wait()
	close(stop)
	readerWG.Wait()

	// 精确关系数：每个写者 relsPerWriter 条 + 1 条共享关系。
	wantEdges := writers*relsPerWriter + 1
	assert.Equal(t, wantEdges, s.NumEdges(),
		"并发写入后关系数必须精确（少一条就是丢了关系）")

	// AllRelations 与 NumEdges 必须一致，且 hash 不重复。
	rels := s.AllRelations()
	require.Len(t, rels, wantEdges, "AllRelations 应与 NumEdges 一致")
	seen := make(map[string]bool, len(rels))
	for _, rel := range rels {
		assert.False(t, seen[rel.Hash], "关系 hash %s 重复出现", rel.Hash)
		seen[rel.Hash] = true
	}

	// 并发写入的共享关系仍然只算一条，且边权没有被叠加。
	assert.True(t, seen["shared"], "共享关系应存在")
	assert.Equal(t, 1, s.adjacency["shared"]["hub"],
		"共享关系被并发写入多次后，边权仍应是 1")

	// 节点数必须精确：writers 个 subject + 7 个 object + Shared + Hub。
	wantNodes := writers + 7 + 2
	assert.Equal(t, wantNodes, s.NumNodes(), "并发写入后节点数必须精确")

	// 邻接与关系表必须一致：每个关系的两端都互为邻居。
	for _, rel := range rels {
		neighbors := s.GetNeighbors(rel.Subject)
		assert.Contains(t, neighbors, Canonicalize(rel.Object),
			"关系 %s 的两端应互为邻居", rel.Hash)
	}
}
