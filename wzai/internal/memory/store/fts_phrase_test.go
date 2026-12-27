package store

// fts_phrase_test.go —— FTS5 中文检索的 phrase 语义与单字 CJK 覆盖。
//
// ## 背景
//
// 我们用 SQLite 的 FTS5 做全文检索，但 FTS5 自带的 unicode61 分词器
// 把一整串中文当成**一个** token（「数据库迁移到新版本」是一个 token），
// 没法做子串检索。Hermes 为此写了 C 扩展 native/fts5_cjk（cjk_unicode61
// = unicode61 + CJK bigram），但我们的驱动是**纯 Go** 的 modernc.org/sqlite，
// 没有 load_extension，装不了 .so/.dll ⇒ 走**纯 Go 对齐语义**这条路。
//
// 真正的差距不在「能不能切中文」（我们早就在切 bigram 了），
// 而在两处：
//
//  1. **查询侧用 OR 而不是 phrase**：查「数据库」会同时命中
//     「数据库迁移到新版本」与「数据备份策略」—— 后者只是碰巧含有
//     「数据」这个 bigram，与用户要找的「数据库」不是一回事。
//     噪声召回会被注入模型上下文，既挤占预算又可能把模型带偏。
//  2. **索引侧从不产生单字 CJK token**：查「库」永远 0 命中；
//     混合查询「库 go」里的「库」还会被整个丢掉
//     （单字回退只在「全无 token」时才触发）。
//
// 本文件钉住这两条行为。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ftsPhraseCorpus 是 phrase 测试用的语料。
//
// 刻意让「数据库」与「数据备份策略」共享 bigram「数据」：
// 只有 phrase 语义（bigram 必须连续且有序）才能把它们区分开。
var ftsPhraseCorpus = []struct {
	hash    string
	content string
}{
	{"f1", "数据库迁移到新版本"},
	{"f2", "数据备份策略"},
	{"f3", "记忆检索系统"},
}

// newFTSPhraseStore 建立一个带 phrase 语料的测试库。
func newFTSPhraseStore(t *testing.T) *Metadata {
	t.Helper()
	m, err := Open(t.TempDir())
	require.NoError(t, err, "打开测试库失败")
	t.Cleanup(func() { _ = m.Close() })
	for _, doc := range ftsPhraseCorpus {
		require.NoError(t, m.AddParagraph(doc.hash, doc.content, "test", nil),
			"写入段落 %s 失败", doc.hash)
	}
	return m
}

// TestFTSPhraseQueryAvoidsCrossSegmentNoise 验证中文查询用 **phrase 语义**，
// 不会因为共享 bigram 而召回无关文档。
//
// 具体断言（表驱动）：
//   - query「数据库」**只**命中 f1（「数据库迁移到新版本」），
//     **不**命中 f2（「数据备份策略」—— 共享 bigram「数据」但不是「数据库」）；
//   - query「备份策略」只命中 f2（对称地验证）；
//   - query「记忆检索」命中 f3。
//
// 两条检索路径（FTS5 与 in-Go 倒排索引）都必须满足同样的断言 ——
// 它们是同一个功能的两种实现，结果集必须一致。
func TestFTSPhraseQueryAvoidsCrossSegmentNoise(t *testing.T) {
	cases := []struct {
		name  string
		query string
		// wantHashes 是期望命中的文档集合。
		wantHashes []string
		// wantAbsent 是期望**不**命中的文档集合。
		wantAbsent []string
	}{
		{
			name:       "「数据库」不命中「数据备份策略」",
			query:      "数据库",
			wantHashes: []string{"f1"},
			wantAbsent: []string{"f2", "f3"},
		},
		{
			name:       "「备份策略」只命中第二条",
			query:      "备份策略",
			wantHashes: []string{"f2"},
			wantAbsent: []string{"f1", "f3"},
		},
		{
			name:       "「记忆检索」命中第三条",
			query:      "记忆检索",
			wantHashes: []string{"f3"},
			wantAbsent: []string{"f1", "f2"},
		},
	}

	m := newFTSPhraseStore(t)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// FTS5 路径。
			ftsSet := hitHashes(m.searchFTS5(tc.query, 50, nil))
			for _, want := range tc.wantHashes {
				assert.True(t, ftsSet[want],
					"FTS5 路径：查询 %q 应命中 %s，实际命中 %v", tc.query, want, ftsSet)
			}
			for _, absent := range tc.wantAbsent {
				assert.False(t, ftsSet[absent],
					"FTS5 路径：查询 %q 不应命中 %s（共享 bigram 造成的噪声召回），实际命中 %v",
					tc.query, absent, ftsSet)
			}

			// in-Go 倒排索引路径（FTS5 不可用时的 fallback）：
			// 必须给出**完全相同**的结果集。
			invSet := hitHashes(m.searchInverted(tc.query, 50, nil))
			assert.Equal(t, ftsSet, invSet,
				"两条检索路径对查询 %q 的结果集不一致：FTS5=%v 倒排索引=%v",
				tc.query, ftsSet, invSet)

			// 统一入口也要一致。
			assert.Equal(t, ftsSet, hitHashes(m.SearchFTS(tc.query, 50, nil)),
				"统一入口 SearchFTS 与 searchFTS5 的结果集不一致")
		})
	}
}

// TestFTSSingleCharacterCJKQueryMatches 验证**单字 CJK** 查询能命中，
// 且混合查询里的单字 CJK 不会被丢掉。
//
// 以前单字回退只在「整个查询没有任何 token」时才触发，
// 所以：
//   - 索引侧从不产生单字 token（cjkRe 要求 ≥2 字）⇒ 查「库」永远 0 命中；
//   - 混合查询「库 go」里的「库」被整个丢掉 ⇒ 即使文档里有「库」也搜不到。
//
// 现在：
//   - 索引侧遇到**孤立**的 1 字 CJK run 会存 **unigram**
//     （「AI 与 库 备份」里的「库」是一个独立的 run ⇒ 索引里有 unigram「库」）；
//   - 查询侧每个 1 字 CJK run 都单独成 token（不再只在「全无 token」时回退）。
//
// 注意语义边界（与 Hermes 的 cjk_unicode61 一致）：
// **长 run 里的单字不单独成 token**。「代码库管理」是一个 5 字 run，
// 它的索引 token 是「代码 码库 库管 管理」，其中没有独立的「库」——
// 所以查「库」不会命中「代码库管理」。
// 这不是缺陷而是 bigram 的固有性质：bigram 用**相邻两个字符**表达位置，
// 单个字符的位置信息只能靠它旁边的字符推断。
func TestFTSSingleCharacterCJKQueryMatches(t *testing.T) {
	m, err := Open(t.TempDir())
	require.NoError(t, err, "打开测试库失败")
	t.Cleanup(func() { _ = m.Close() })

	// g1 里的「库」是一个**孤立**的 1 字 CJK run（前后都是分隔符）。
	require.NoError(t, m.AddParagraph("g1", "AI 与 库 备份", "test", nil))
	// g2 是对照：含 go，但不含单字 run 的「库」。
	require.NoError(t, m.AddParagraph("g2", "go 备份策略", "test", nil))

	t.Run("单字 CJK 查询能命中", func(t *testing.T) {
		ftsSet := hitHashes(m.searchFTS5("库", 50, nil))
		assert.True(t, ftsSet["g1"],
			"FTS5 路径：查询单字「库」应命中 g1，实际命中 %v", ftsSet)
		assert.False(t, ftsSet["g2"],
			"FTS5 路径：查询单字「库」不应命中 g2，实际命中 %v", ftsSet)

		invSet := hitHashes(m.searchInverted("库", 50, nil))
		assert.Equal(t, ftsSet, invSet,
			"两条检索路径对单字查询「库」的结果集不一致：FTS5=%v 倒排索引=%v",
			ftsSet, invSet)
	})

	t.Run("混合查询里的单字 CJK 不丢", func(t *testing.T) {
		// 「库 go」：go 在 g2 里，库 在 g1 里。
		// 单字「库」不能被丢掉 —— 丢掉的话 g1 就搜不到了。
		ftsSet := hitHashes(m.searchFTS5("库 go", 50, nil))
		assert.True(t, ftsSet["g1"],
			"FTS5 路径：混合查询「库 go」应命中含「库」的 g1，实际命中 %v", ftsSet)

		invSet := hitHashes(m.searchInverted("库 go", 50, nil))
		assert.Equal(t, ftsSet, invSet,
			"两条检索路径对混合查询「库 go」的结果集不一致：FTS5=%v 倒排索引=%v",
			ftsSet, invSet)
	})
}
