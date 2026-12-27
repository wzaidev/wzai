package store

// FTS5 与 in-Go 倒排索引两条检索路径的等价性回归测试（store.go）。
//
// 这两条路径是同一个功能的两种实现：FTS5 不可用时自动回退到倒排索引。
// 因此「同一个查询、同一个语料，两条路径必须给出**同一个结果集**」
// 是不变式 —— 否则一次 SQLite 升级/驱动变化就会让记忆检索的行为突变
// （同样的问题，昨天能搜到今天搜不到）。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parityCorpus 是两条路径共用的测试语料。
//
// 刻意覆盖了几种「容易让两条路径分道扬镳」的内容：
//   - 纯英文词；
//   - 带下划线的标识符（unicode61 会把下划线当分隔符）；
//   - 带连字符的词；
//   - 中文（2-gram）；
//   - 中英混排；
//   - 数字与符号。
var parityCorpus = []struct {
	hash    string
	content string
}{
	{"d1", "machine learning algorithm"},
	{"d2", "hello world service"},
	{"d3", "foo_bar baz"},
	{"d4", "hello-world service"},
	{"d5", "记忆检索系统"},
	{"d6", "数据库 迁移 方案"},
	{"d7", "100% 完成度"},
	{"d8", "C++ 和 Rust"},
	{"d9", "under_score and mixed_case"},
}

// newParityStore 建立一个带完整语料的测试库。
func newParityStore(t *testing.T) *Metadata {
	t.Helper()
	m, err := Open(t.TempDir())
	require.NoError(t, err, "打开测试库失败")
	t.Cleanup(func() {
		_ = m.Close()
	})
	for _, doc := range parityCorpus {
		require.NoError(t, m.AddParagraph(doc.hash, doc.content, "test", nil),
			"写入段落 %s 失败", doc.hash)
	}
	return m
}

// parityResultSets 把命中列表转成结果集（用于比较两条路径的等价性）。
func parityResultSets(hits []FTSHit) map[string]bool {
	out := make(map[string]bool, len(hits))
	for _, h := range hits {
		out[h.Hash] = true
	}
	return out
}

// TestFTSAndInvertedIndexReturnSameResults 验证两条检索路径**行为等价**：
// 同一语料、同一查询，FTS5 路径与 in-Go 倒排索引路径必须返回相同的文档 ID 集合。
//
// 分数可以不同（两者的 BM25 归一化方式本就不同），
// 但**结果集必须一致** —— 这正是「可以自由切换后端」的前提。
//
// 曾经真实存在的分歧：
//   - 下划线：unicode61 把 "foo_bar" 切成 "foo" 与 "bar"，
//     而 in-Go 分词器把 "foo_bar" 当成一个完整 token，
//     于是查 "foo" 时 FTS5 命中、倒排索引一条都搜不到。
//     修复见 TokenizeForFTS（把下划线当分隔符，与 unicode61 对齐）。
func TestFTSAndInvertedIndexReturnSameResults(t *testing.T) {
	// 查询覆盖：单词、下划线词的各组成部分、连字符词、中文、
	// 中英混排、数字，以及多个词（OR 语义）。
	queries := []string{
		"machine",
		"learning",
		"foo",
		"bar",
		"foo_bar",
		"under_score",
		"score",
		"mixed",
		"case",
		"hello",
		"world",
		"service",
		"hello-world",
		"记忆",
		"检索",
		"系统",
		"数据库",
		"迁移",
		"完成",
		"100",
		"rust",
		"machine learning",
		"数据库 迁移",
		"nonexistentterm",
	}

	m := newParityStore(t)

	for _, query := range queries {
		t.Run(query, func(t *testing.T) {
			// 直接调用两条路径的实现（而不是改 m.ftsReady 这个共享字段 ——
			// 那样做本身就会制造数据竞争）。
			ftsHits := m.searchFTS5(query, 50, nil)
			invHits := m.searchInverted(query, 50, nil)

			ftsSet := parityResultSets(ftsHits)
			invSet := parityResultSets(invHits)

			assert.Equal(t, ftsSet, invSet,
				"两条检索路径对查询 %q 的结果集不一致：FTS5=%v 倒排索引=%v",
				query, ftsSet, invSet)
		})
	}

	// 防呆：至少要有一条查询在两条路径上都命中，
	// 否则上面的比对可能因为「两边都是空集」而假通过。
	m2 := newParityStore(t)
	require.NotEmpty(t, m2.searchFTS5("machine", 50, nil), "FTS5 路径应能命中 machine")
	require.NotEmpty(t, m2.searchInverted("machine", 50, nil), "倒排索引路径应能命中 machine")
	require.NotEmpty(t, m2.searchFTS5("记忆", 50, nil), "FTS5 路径应能命中中文")
	require.NotEmpty(t, m2.searchInverted("记忆", 50, nil), "倒排索引路径应能命中中文")
	require.NotEmpty(t, m2.searchFTS5("foo", 50, nil), "FTS5 路径应能命中 foo")
	require.NotEmpty(t, m2.searchInverted("foo", 50, nil), "倒排索引路径应能命中 foo")
}

// TestSearchHandlesPunctuationAndQuotes 验证带标点与 FTS5 运算符的查询
// 不会让检索崩溃、报错，更不会「静默返回全部文档」。
//
// 覆盖的输入：引号（未闭合 / 成对 / 转义）、前缀通配符 *、
// 布尔运算符 AND / OR / NOT、连字符负号，以及各种纯标点。
//
// 期望行为：
//   - 不 panic、不报错；
//   - 结果集是**有界**的：纯标点查询不应命中任何文档；
//   - 含有效词的查询命中的是真正相关的文档，而不是「全部」。
func TestSearchHandlesPunctuationAndQuotes(t *testing.T) {
	// corpusSize 是语料文档数，用来判断「是否返回了全部」。
	const corpusSize = 4

	m, err := Open(t.TempDir())
	require.NoError(t, err, "打开测试库失败")
	defer m.Close()

	docs := []struct{ hash, content string }{
		{"p1", "machine learning algorithm"},
		{"p2", "hello world service"},
		{"p3", "记忆检索系统"},
		{"p4", "数据库 迁移 方案"},
	}
	for _, doc := range docs {
		require.NoError(t, m.AddParagraph(doc.hash, doc.content, "test", nil))
	}

	tests := []struct {
		name string
		// query 是带标点/运算符的检索词。
		query string
		// wantEmpty 表示期望命中为空（纯标点、无法分词的输入）。
		wantEmpty bool
		// wantHashes 表示期望命中的文档集合（nil 表示不限定具体集合，
		// 只要求结果有界且不含全部文档）。
		wantHashes []string
	}{
		{name: "纯引号", query: `"`, wantEmpty: true},
		{name: "未闭合引号", query: `"machine`, wantHashes: []string{"p1"}},
		{name: "成对引号", query: `"machine"`, wantHashes: []string{"p1"}},
		{name: "多余引号", query: `""machine""`, wantHashes: []string{"p1"}},
		{name: "前缀通配符", query: `machine*`, wantHashes: []string{"p1"}},
		{name: "前置换乱通配符", query: `*machine`, wantHashes: []string{"p1"}},
		{name: "布尔 AND", query: `machine AND learning`, wantHashes: []string{"p1"}},
		{name: "布尔 OR", query: `machine OR memory`, wantHashes: []string{"p1"}},
		{name: "布尔 NOT", query: `machine NOT learning`, wantHashes: []string{"p1"}},
		{name: "负号前缀", query: `-machine`, wantHashes: []string{"p1"}},
		{name: "连字符", query: `hello-world`, wantHashes: []string{"p2"}},
		{name: "纯星号", query: `*`, wantEmpty: true},
		{name: "纯连字符", query: `-`, wantEmpty: true},
		{name: "纯括号", query: `()`, wantEmpty: true},
		{name: "纯冒号", query: `:`, wantEmpty: true},
		{name: "纯分号", query: `;`, wantEmpty: true},
		{name: "纯感叹号", query: `!`, wantEmpty: true},
		{name: "纯反斜杠", query: `\`, wantEmpty: true},
		{name: "纯换行", query: "\n", wantEmpty: true},
		{name: "NEAR 语法", query: `near(machine learning)`, wantHashes: []string{"p1"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// FTS5 路径：不得 panic。
			var ftsHits []FTSHit
			require.NotPanics(t, func() {
				ftsHits = m.searchFTS5(tt.query, 50, nil)
			}, "FTS5 路径不应 panic")

			// 倒排索引路径：不得 panic。
			var invHits []FTSHit
			require.NotPanics(t, func() {
				invHits = m.searchInverted(tt.query, 50, nil)
			}, "倒排索引路径不应 panic")

			// 两条路径必须给出一致的结果集。
			assert.Equal(t, parityResultSets(ftsHits), parityResultSets(invHits),
				"两条检索路径对带标点的查询 %q 结果不一致", tt.query)

			// 统一入口 SearchFTS 也不得 panic。
			require.NotPanics(t, func() {
				m.SearchFTS(tt.query, 50, nil)
			}, "SearchFTS 不应 panic")

			ftsSet := parityResultSets(ftsHits)
			invSet := parityResultSets(invHits)

			if tt.wantEmpty {
				assert.Empty(t, ftsSet, "纯标点查询 %q 不应命中任何文档", tt.query)
				assert.Empty(t, invSet, "纯标点查询 %q 不应命中任何文档", tt.query)
				return
			}

			// 结果集必须有界：不能「静默返回全部文档」。
			assert.Less(t, len(ftsSet), corpusSize,
				"查询 %q 返回了全部 %d 篇文档，说明过滤失效了", tt.query, corpusSize)

			for _, want := range tt.wantHashes {
				assert.True(t, ftsSet[want],
					"查询 %q 应命中 %s，实际命中: %v", tt.query, want, ftsSet)
				assert.True(t, invSet[want],
					"查询 %q 应命中 %s，实际命中: %v", tt.query, want, invSet)
			}
		})
	}
}
