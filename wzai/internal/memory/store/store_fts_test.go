package store

// FTS5 索引一致性与检索口径的回归测试（store.go）。
//
// 覆盖三个曾经存在的真实缺陷：
//   - 外部内容表「建表 ≠ 建索引」：重启后索引是空的，记忆检索一条都搜不到；
//   - AddParagraph 承诺「hash 已存在时更新内容」，实际没更新，
//     而 FTS 索引却拿到了新内容 —— 数据库与索引分叉；
//   - FTS5 路径先 LIMIT 再按可见性过滤，in-Go 倒排路径先过滤再 LIMIT，
//     两条路径口径不一致，会漏掉本该命中的记忆。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFTSIndexSurvivesReopen 验证重启后仍能检索到已有段落。
//
// 外部内容表（content='paragraphs'）的索引是独立的一份结构，
// 只 CREATE TABLE 不会把已有行写进索引 —— 那样重启后索引是空的，
// 全文检索会一条都搜不到。
func TestFTSIndexSurvivesReopen(t *testing.T) {
	dir := t.TempDir()

	m, err := Open(dir)
	require.NoError(t, err)
	require.Contains(t, []string{"fts5", "inverted"}, m.FTSMode())
	require.NoError(t, m.AddParagraph("h1", "数据库迁移到新版本", "test", nil))
	require.NoError(t, m.AddParagraph("h2", "索引重建策略", "test", nil))
	require.NoError(t, m.Close())

	// 用同一个目录重新打开（模拟进程重启）。
	m2, err := Open(dir)
	require.NoError(t, err)
	defer m2.Close()

	hits := m2.SearchFTS("数据库", 10, nil)
	require.NotEmpty(t, hits, "重启后应仍能检索到已有段落")
	found := false
	for _, h := range hits {
		if h.Hash == "h1" {
			found = true
		}
	}
	assert.True(t, found, "重启后应能命中 h1，实际命中: %v", hits)
}

// TestAddParagraphUpdatesExistingContent 验证重复写入同一个 hash 会更新内容。
func TestAddParagraphUpdatesExistingContent(t *testing.T) {
	m, err := Open(t.TempDir())
	require.NoError(t, err)
	defer m.Close()

	// 两段中文要**没有任何共享的 2-gram**，否则「旧内容」里的
	// 某个二字片段也会命中新内容（那是分词召回的正常行为，不是缺陷）。
	require.NoError(t, m.AddParagraph("h1", "咖啡拉花", "test", nil))
	require.NoError(t, m.AddParagraph("h1", "陶瓷茶杯", "test", nil))

	p, err := m.GetParagraph("h1")
	require.NoError(t, err)
	assert.Equal(t, "陶瓷茶杯", p.Content, "hash 已存在时内容应被更新")

	// 索引与数据库必须一致：新关键词能搜到，旧关键词搜不到。
	hits := m.SearchFTS("陶瓷", 10, nil)
	require.NotEmpty(t, hits, "新内容应可检索")
	hits = m.SearchFTS("咖啡", 10, nil)
	for _, h := range hits {
		assert.NotEqual(t, "h1", h.Hash, "旧内容不应再命中")
	}
}

// TestSearchFTSFindsChineseContent 验证中文全文检索可用。
//
// 这是整个记忆系统最要命的一个坑：unicode61 分词器把一整串中文当成**一个**
// token（「数据库迁移到新版本」是一个 token），而查询侧走的是中文 2-gram
// （「数据」「据库」…）。两边对不上时，中文检索几乎搜不到任何东西，
// 而英文（单词即 token）却完全正常 —— 极难排查。
func TestSearchFTSFindsChineseContent(t *testing.T) {
	m, err := Open(t.TempDir())
	require.NoError(t, err)
	defer m.Close()

	require.NoError(t, m.AddParagraph("h1", "数据库迁移到新版本", "test", nil))
	require.NoError(t, m.AddParagraph("h2", "记忆检索系统", "test", nil))

	hits := m.SearchFTS("数据库", 10, nil)
	require.NotEmpty(t, hits, "中文子串应能检索到")
	found := false
	for _, h := range hits {
		if h.Hash == "h1" {
			found = true
		}
	}
	assert.True(t, found, "应命中 h1，实际: %v", hits)

	hits = m.SearchFTS("检索", 10, nil)
	require.NotEmpty(t, hits, "中文子串应能检索到")
	found = false
	for _, h := range hits {
		if h.Hash == "h2" {
			found = true
		}
	}
	assert.True(t, found, "应命中 h2，实际: %v", hits)
}

// TestSearchFTSFindsEnglishContent 验证英文检索仍然正常。
func TestSearchFTSFindsEnglishContent(t *testing.T) {
	m, err := Open(t.TempDir())
	require.NoError(t, err)
	defer m.Close()

	require.NoError(t, m.AddParagraph("h1", "hello world programming", "test", nil))
	hits := m.SearchFTS("world", 10, nil)
	require.NotEmpty(t, hits)
	assert.Equal(t, "h1", hits[0].Hash)
}

// TestSearchFTSAppliesAllowedHashesBeforeLimit 验证可见性过滤发生在 LIMIT 之前。
//
// 允许集合里的段落即使排在 BM25 的后面，也必须能被检索到；
// 之前 FTS5 路径先取前 limit 条再过滤，会把它整个漏掉。
func TestSearchFTSAppliesAllowedHashesBeforeLimit(t *testing.T) {
	m, err := Open(t.TempDir())
	require.NoError(t, err)
	defer m.Close()

	// 词频越高 BM25 越靠前：h1 > h2 > h3。
	require.NoError(t, m.AddParagraph("h1", "apple apple apple apple", "test", nil))
	require.NoError(t, m.AddParagraph("h2", "apple apple apple", "test", nil))
	require.NoError(t, m.AddParagraph("h3", "apple", "test", nil))

	allowed := map[string]bool{"h3": true}
	hits := m.SearchFTS("apple", 1, allowed)
	require.Len(t, hits, 1, "允许集合里的段落不应被 LIMIT 漏掉")
	assert.Equal(t, "h3", hits[0].Hash)
}

// TestSearchFTSEmptyAllowedSet 验证允许集合为空时返回空结果。
func TestSearchFTSEmptyAllowedSet(t *testing.T) {
	m, err := Open(t.TempDir())
	require.NoError(t, err)
	defer m.Close()

	require.NoError(t, m.AddParagraph("h1", "apple", "test", nil))
	assert.Empty(t, m.SearchFTS("apple", 10, map[string]bool{}))
	assert.Empty(t, m.SearchFTS("apple", 10, map[string]bool{"other": true}))
}
