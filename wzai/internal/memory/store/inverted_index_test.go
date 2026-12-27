package store

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openTestStore 打开一个使用独立临时目录的记忆库。
func openTestStore(t *testing.T) *Metadata {
	t.Helper()
	m, err := Open(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = m.Close()
	})
	return m
}

// hitHashes 把命中列表转成 hash 集合，便于比较两条检索路径的结果。
func hitHashes(hits []FTSHit) map[string]bool {
	out := make(map[string]bool, len(hits))
	for _, h := range hits {
		out[h.Hash] = true
	}
	return out
}

// TestInvertedIndexAndFTS5Parity 验证 FTS5 路径与 in-Go 倒排索引路径
// 对同一语料、同一查询返回**相同的结果集合**。
//
// 这是 fallback 的基本前提：如果两条路径结果不一致，那么
// 「今天能用 FTS5、明天 SQLite 升级失败」就会让检索行为突变。
//
// 注意：直接调用 searchFTS5 / searchInverted，而不是改 m.ftsReady ——
// 后者是共享字段，测试里并发改它本身就是制造数据竞争。
func TestInvertedIndexAndFTS5Parity(t *testing.T) {
	m := openTestStore(t)

	corpus := []struct {
		hash    string
		content string
	}{
		{"h1", "machine learning algorithm"},
		{"h2", "learning machine model"},
		{"h3", "database query optimization"},
		{"h4", "机器学习模型训练"},
		{"h5", "数据库查询优化"},
		{"h6", "unrelated text about cooking"},
	}
	for _, c := range corpus {
		require.NoError(t, m.AddParagraph(c.hash, c.content, "test", nil))
	}

	for _, query := range []string{"machine", "learning", "machine learning", "机器", "学习", "database", "nonexistentterm"} {
		t.Run(query, func(t *testing.T) {
			ftsHits := m.searchFTS5(query, 20, nil)
			invHits := m.searchInverted(query, 20, nil)

			assert.Equal(t, hitHashes(ftsHits), hitHashes(invHits),
				"两条检索路径对查询 %q 的结果集合不一致", query)
		})
	}

	// 防呆：至少要有一条查询在两条路径上都命中，
	// 否则上面的比对可能因为「两边都是空集」而假通过。
	ftsHits := m.searchFTS5("machine", 20, nil)
	require.NotEmpty(t, ftsHits, "FTS5 路径应能命中 machine")
	require.NotEmpty(t, m.searchInverted("machine", 20, nil), "倒排索引路径应能命中 machine")
	require.NotEmpty(t, m.searchFTS5("机器", 20, nil), "FTS5 路径应能命中中文")
	require.NotEmpty(t, m.searchInverted("机器", 20, nil), "倒排索引路径应能命中中文")
}

// TestInvertedIndexAndFTS5ParityWithAllowedHashes 验证带 allowedHashes 过滤时
// 两条路径的过滤口径也一致（过滤先于截断）。
func TestInvertedIndexAndFTS5ParityWithAllowedHashes(t *testing.T) {
	m := openTestStore(t)

	for i := 0; i < 6; i++ {
		hash := fmt.Sprintf("h%d", i)
		require.NoError(t, m.AddParagraph(hash, "shared keyword content", "test", nil))
	}
	allowed := map[string]bool{"h1": true, "h3": true}

	ftsHits := m.searchFTS5("shared", 2, allowed)
	invHits := m.searchInverted("shared", 2, allowed)

	assert.Equal(t, hitHashes(ftsHits), hitHashes(invHits),
		"两条检索路径在 allowedHashes 过滤下的结果集合不一致")
	// 过滤先于截断：limit=2 但允许集有 2 条，应该都能拿到
	assert.Len(t, ftsHits, 2)
	assert.Len(t, invHits, 2)
}

// TestInvertedIndexDocCountTracksLiveDocuments 验证 docCount 跟随实际文档数。
//
// 之前 docCount 每次 Add 都 +1、Delete 从不 -1，
// 于是 BM25 的 N 越滚越大，IDF 被压低（「稀有词不再稀有」）。
func TestInvertedIndexDocCountTracksLiveDocuments(t *testing.T) {
	m := openTestStore(t)

	require.NoError(t, m.AddParagraph("d1", "alpha content", "test", nil))
	require.NoError(t, m.AddParagraph("d2", "beta content", "test", nil))
	assert.Equal(t, 2, m.docCount, "两条段落后 docCount 应为 2")

	// 删除一条 → docCount 必须同步减少
	require.NoError(t, m.DeleteParagraph("d1"))
	assert.Equal(t, 1, m.docCount, "删除一条后 docCount 应为 1")

	// 重复写入同一个 hash 不应重复计数
	require.NoError(t, m.AddParagraph("d2", "beta updated content", "test", nil))
	assert.Equal(t, 1, m.docCount, "重复写入同一 hash 不应增加 docCount")

	// 再加两条 → 回到 3
	require.NoError(t, m.AddParagraph("d3", "gamma content", "test", nil))
	require.NoError(t, m.AddParagraph("d4", "delta content", "test", nil))
	assert.Equal(t, 3, m.docCount, "新增两条后 docCount 应为 3")
}

// TestInvertedIndexPopulatedWhenFTS5Available 验证 FTS5 可用时倒排索引同样被维护。
//
// 之前倒排索引只在 FTS5 不可用的分支里写，于是
// 「运行中切到 fallback 路径」会一条都搜不到。
func TestInvertedIndexPopulatedWhenFTS5Available(t *testing.T) {
	m := openTestStore(t)

	require.NoError(t, m.AddParagraph("h1", "hello inverted world", "test", nil))

	// FTS5 可用时倒排索引也应有内容
	assert.NotEmpty(t, m.invertedIndex, "FTS5 可用时倒排索引不应为空")
	assert.Equal(t, 1, m.docCount)

	// fallback 路径依然能搜到
	hits := m.searchInverted("inverted", 10, nil)
	require.NotEmpty(t, hits, "切到 fallback 路径后应能搜到已写入的段落")
	assert.True(t, hitHashes(hits)["h1"])
}

// TestInvertedIndexSurvivesReopen 验证重启（重新打开同一个库）后
// 倒排索引被回填 —— 否则进程重启后 fallback 路径就是空的。
func TestInvertedIndexSurvivesReopen(t *testing.T) {
	dir := t.TempDir()

	m, err := Open(dir)
	require.NoError(t, err)
	require.NoError(t, m.AddParagraph("h1", "persistent inverted content", "test", nil))
	require.NoError(t, m.Close())

	m2, err := Open(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = m2.Close() })

	assert.Equal(t, 1, m2.docCount, "重新打开后倒排索引应已回填")

	hits := m2.searchInverted("persistent", 10, nil)
	require.NotEmpty(t, hits, "重启后 fallback 路径应能搜到已有段落")
	assert.True(t, hitHashes(hits)["h1"])
}

// TestInvertedIndexConcurrentAccess 验证倒排索引的并发安全。
//
// 之前 updateInvertedIndex 不加锁地写 map，而 searchInverted 同时在读 ——
// 真实的数据竞争，`go test -race` 会报 DATA RACE。
//
// 这里让「写入」与「倒排检索」并发进行：写入走 AddParagraph（会更新倒排索引），
// 检索走 searchInverted（只读倒排索引）。两条路径之间靠 invMu 协调。
func TestInvertedIndexConcurrentAccess(t *testing.T) {
	m := openTestStore(t)

	const goroutines = 8
	const iterations = 25

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				hash := fmt.Sprintf("g%d-%d", g, i)
				_ = m.AddParagraph(hash, fmt.Sprintf("concurrent content %d %d", g, i), "test", nil)
				// 检索与写入并发进行
				m.searchInverted("concurrent", 10, nil)
			}
		}(g)
	}
	wg.Wait()

	// 并发写完之后 docCount 必须等于实际段落数
	assert.Equal(t, int(m.CountParagraphs()), m.docCount,
		"并发写入后 docCount 应等于活跃段落数")
}
