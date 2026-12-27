package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuildFTSMatchQuery 验证 FTS5 MATCH 查询构造与转义。
func TestBuildFTSMatchQuery(t *testing.T) {
	tests := []struct {
		name      string
		query     string
		wantEmpty bool
		contains  []string // 应包含的子串
	}{
		{
			name:      "简单英文",
			query:     "hello world",
			wantEmpty: false,
			contains:  []string{`"hello"`, `"world"`, "OR"},
		},
		{
			name:      "中文分词",
			query:     "记忆检索",
			wantEmpty: false,
			// CJK 查询用 phrase 语义：bigram 连续且有序，
			// 所以「记忆检索」→ bigram 序列「记忆 忆检 检索」。
			// 以前这里是「"记忆" OR "检索"」，
			// 查「记忆」会命中任何含「记忆」bigram 的文档（噪声召回）。
			contains: []string{`"记忆 忆检 检索"`},
		},
		{
			name:      "空查询",
			query:     "",
			wantEmpty: true,
		},
		{
			name:      "仅空格",
			query:     "   ",
			wantEmpty: true,
		},
		{
			name:      "混合中英",
			query:     "python 编程 language",
			wantEmpty: false,
			// 英文词各自成组（组间 OR）；中文片段是 phrase。
			contains: []string{`"python"`, `"编程"`, `"language"`, "OR"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := BuildFTSMatchQuery(tt.query)
			if tt.wantEmpty {
				assert.Empty(t, result)
				return
			}
			assert.NotEmpty(t, result)
			for _, s := range tt.contains {
				assert.Contains(t, result, s)
			}
		})
	}
}

// TestEscapeFTSQuery 验证双引号转义。
func TestEscapeFTSQuery(t *testing.T) {
	assert.Equal(t, `hello""world`, EscapeFTSQuery(`hello"world`))
	assert.Equal(t, `normal`, EscapeFTSQuery(`normal`))
}

// TestTokenizeForFTS 验证分词逻辑。
func TestTokenizeForFTS(t *testing.T) {
	// 英文
	tokens := TokenizeForFTS("hello world test")
	assert.Contains(t, tokens, "hello")
	assert.Contains(t, tokens, "world")
	assert.Contains(t, tokens, "test")

	// 中文 2+ 字：CJK 连续段切成**重叠 bigram**。
	tokens = TokenizeForFTS("记忆检索系统")
	assert.Contains(t, tokens, "记忆")
	assert.Contains(t, tokens, "忆检")
	assert.Contains(t, tokens, "检索")
	assert.Contains(t, tokens, "系统")
	// 整段不再入索引（它是死重量：查询侧只产出 bigram，永远匹配不上整段）。
	assert.NotContains(t, tokens, "记忆检索系统")

	// 单字 CJK：产出 unigram（否则单字查询永远 0 命中）。
	tokens = TokenizeForFTS("库")
	assert.Contains(t, tokens, "库")

	// 混合查询里的单字 CJK 不该被丢掉（以前只在「全无 token」时才回退）。
	tokens = TokenizeForFTS("库 go")
	assert.Contains(t, tokens, "库")
	assert.Contains(t, tokens, "go")

	// 空字符串
	tokens = TokenizeForFTS("")
	assert.Nil(t, tokens)
}

// TestFTS5OrInverted 验证 FTS5 可用时使用 fts5 模式，否则使用 inverted 模式。
func TestFTS5OrInverted(t *testing.T) {
	tmpDir := t.TempDir()

	m, err := Open(tmpDir)
	require.NoError(t, err)
	defer m.Close()

	// modernc/sqlite 应支持 FTS5
	assert.Contains(t, []string{"fts5", "inverted"}, m.FTSMode())

	// 写入测试数据
	err = m.AddParagraph("hash1", "hello world programming", "test", nil)
	require.NoError(t, err)

	err = m.AddParagraph("hash2", "good morning world", "test", nil)
	require.NoError(t, err)

	// 检索
	hits := m.SearchFTS("world", 10, nil)
	require.NotEmpty(t, hits)
	// 两条都应命中
	hashes := make(map[string]bool)
	for _, h := range hits {
		hashes[h.Hash] = true
	}
	assert.True(t, hashes["hash1"])
	assert.True(t, hashes["hash2"])
}

// TestParagraphCRUD 验证段落的增删查。
func TestParagraphCRUD(t *testing.T) {
	tmpDir := t.TempDir()

	m, err := Open(tmpDir)
	require.NoError(t, err)
	defer m.Close()

	// 创建
	err = m.AddParagraph("p1", "test content here", "source1", map[string]any{"key": "value"})
	require.NoError(t, err)

	// 读取
	p, err := m.GetParagraph("p1")
	require.NoError(t, err)
	assert.Equal(t, "test content here", p.Content)
	assert.Equal(t, "source1", p.Source)
	assert.Contains(t, p.Metadata, "key")

	// 删除
	err = m.DeleteParagraph("p1")
	require.NoError(t, err)

	// 删除后读取应失败
	_, err = m.GetParagraph("p1")
	assert.Error(t, err)
}

// TestSearchFTSWithAllowedHashes 验证集合过滤。
func TestSearchFTSWithAllowedHashes(t *testing.T) {
	tmpDir := t.TempDir()

	m, err := Open(tmpDir)
	require.NoError(t, err)
	defer m.Close()

	m.AddParagraph("h1", "apple banana", "test", nil)
	m.AddParagraph("h2", "apple cherry", "test", nil)
	m.AddParagraph("h3", "banana cherry", "test", nil)

	allowed := map[string]bool{"h1": true, "h2": true}
	hits := m.SearchFTS("apple", 10, allowed)
	for _, h := range hits {
		assert.True(t, allowed[h.Hash], "返回了未在 allowed 集合中的 hash: %s", h.Hash)
	}
}

// TestListParagraphs 验证分页列表。
func TestListParagraphs(t *testing.T) {
	tmpDir := t.TempDir()

	m, err := Open(tmpDir)
	require.NoError(t, err)
	defer m.Close()

	for i := 0; i < 5; i++ {
		m.AddParagraph("p"+string(rune('0'+i)), "content "+string(rune('0'+i)), "test", nil)
	}

	paragraphs, total, err := m.ListParagraphs(0, 3)
	require.NoError(t, err)
	assert.Equal(t, int64(5), total)
	assert.Len(t, paragraphs, 3)
}

// TestCountParagraphs 验证计数。
func TestCountParagraphs(t *testing.T) {
	tmpDir := t.TempDir()

	m, err := Open(tmpDir)
	require.NoError(t, err)
	defer m.Close()

	assert.Equal(t, int64(0), m.CountParagraphs())

	m.AddParagraph("p1", "content", "test", nil)
	m.AddParagraph("p2", "content", "test", nil)
	assert.Equal(t, int64(2), m.CountParagraphs())

	m.DeleteParagraph("p1")
	assert.Equal(t, int64(1), m.CountParagraphs())
}

// TestInvertedIndexFallback 验证 in-Go 倒排索引的 BM25 检索。
func TestInvertedIndexFallback(t *testing.T) {
	// 直接测试倒排索引逻辑（不依赖 FTS5 是否可用）
	tmpDir := t.TempDir()

	m, err := Open(tmpDir)
	require.NoError(t, err)
	defer m.Close()

	// 强制使用倒排索引路径
	m.ftsReady = false
	m.ftsMode = "inverted"

	m.AddParagraph("d1", "machine learning algorithm", "test", nil)
	m.AddParagraph("d2", "learning machine model", "test", nil)
	m.AddParagraph("d3", "database query optimization", "test", nil)

	hits := m.SearchFTS("machine learning", 10, nil)
	require.NotEmpty(t, hits)
	// d1 和 d2 应命中
	hashes := make(map[string]bool)
	for _, h := range hits {
		hashes[h.Hash] = true
	}
	assert.True(t, hashes["d1"] || hashes["d2"])
	// d3 不应命中
	assert.False(t, hashes["d3"])
}
