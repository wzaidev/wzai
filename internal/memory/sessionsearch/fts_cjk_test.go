package sessionsearch

// 会话检索 FTS5 的中文分词与短语检索回归测试。
//
// 两个测试都表驱动，且都有界：使用 context.WithTimeout 与 require/assert，
// 不依赖固定 sleep。

import (
	"context"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/visibility"
)

// ftsCJKCorpus 是中文检索测试语料。
//
// m1/m2 共享 bigram「数据」但只有 m1 含「数据库」；m3/m4 分别只含
// 「迁移」「数据库」，用于区分「不带引号=OR」与「引号内=连续短语」。
var ftsCJKCorpus = []db.Message{
	{MessageID: "m1", Platform: "onebot", UserID: "u1", UserNickname: "alice", SessionID: "s1",
		GroupID: strPtr("g1"), ProcessedPlainText: strPtr("数据库迁移到新版本")},
	{MessageID: "m2", Platform: "onebot", UserID: "u2", UserNickname: "bob", SessionID: "s2",
		GroupID: strPtr("g2"), ProcessedPlainText: strPtr("数据备份策略")},
	{MessageID: "m3", Platform: "onebot", UserID: "u3", UserNickname: "carol", SessionID: "s3",
		GroupID: strPtr("g3"), ProcessedPlainText: strPtr("今天只聊迁移计划")},
	{MessageID: "m4", Platform: "onebot", UserID: "u4", UserNickname: "dave", SessionID: "s4",
		GroupID: strPtr("g4"), ProcessedPlainText: strPtr("讨论数据库索引优化")},
}

// newFTSCJKSearcher 建立带中文语料的检索器。
func newFTSCJKSearcher(t *testing.T) *Searcher {
	t.Helper()
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "fts_cjk.db"))
	require.NoError(t, err, "打开测试数据库失败")
	t.Cleanup(func() { _ = db.Close() })

	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := range ftsCJKCorpus {
		row := ftsCJKCorpus[i]
		row.Timestamp = base.Add(time.Duration(i+1) * time.Hour)
		require.NoError(t, gdb.Create(&row).Error, "写入样本消息失败")
	}
	return New(gdb)
}

// searchMessageIDs 执行一次检索并返回命中的消息 ID（排序后）。
func searchMessageIDs(t *testing.T, s *Searcher, query string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hits, err := s.Search(ctx, query, Options{
		Limit:    20,
		Audience: visibility.Audience{IsGroup: true, SessionID: "s1"},
	})
	require.NoError(t, err, "检索失败")
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.MessageID)
	}
	sort.Strings(ids)
	return ids
}

// TestSessionSearchFindsChineseByWord 验证中文能按词搜到。
//
// 中文按 unicode61 的整句匹配会搜不准；这里用 retrieval 的 bigram 口径，
// 「数据库」要求 bigram「数据」「据库」都出现，因此 m1/m4 命中，
// 只共享「数据」的 m2 不命中。
func TestSessionSearchFindsChineseByWord(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "中文双字词命中两条", query: "数据库", want: []string{"m1", "m4"}},
		{name: "中文长词按 bigram 命中", query: "数据库索引", want: []string{"m4"}},
		{name: "共享单个 bigram 不算命中", query: "数据备份", want: []string{"m2"}},
		{name: "另一个中文词", query: "迁移", want: []string{"m1", "m3"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newFTSCJKSearcher(t)
			got := searchMessageIDs(t, s, tc.query)
			assert.Equal(t, tc.want, got, "查询 %q 的命中集合不正确", tc.query)
		})
	}
}

// TestSessionSearchPhraseQueryIsExact 验证引号内是连续短语、不带引号是 OR，
// 并验证重建索引后既有数据仍在。
//
// 场景：先按旧口径建一张 FTS 表（外部内容表 + 默认 unicode61），
// 模拟「既有库分词器不对」；首次检索会触发安全重建，随后断言：
//   - 引号短语比普通词严格；
//   - 不带引号的多个词之间是 OR；
//   - 重建后 mai_messages 的既有数据一条不少，仍可被检索到。
func TestSessionSearchPhraseQueryIsExact(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "引号内要求连续短语", query: `"数据库迁移"`, want: []string{"m1"}},
		{name: "引号短语不匹配分散的同词", query: `"数据库 迁移"`, want: []string{}},
		{name: "不带引号是 OR", query: "数据库 迁移", want: []string{"m1", "m3", "m4"}},
		{name: "不带引号的单词仍按 bigram 召回", query: "数据库", want: []string{"m1", "m4"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newFTSCJKSearcher(t)
			createLegacyFTS5(t, s.gdb)

			got := searchMessageIDs(t, s, tc.query)
			assert.Equal(t, tc.want, got, "查询 %q 的命中集合不正确", tc.query)
		})
	}

	t.Run("重建后既有数据仍在", func(t *testing.T) {
		s := newFTSCJKSearcher(t)
		createLegacyFTS5(t, s.gdb)

		// 触发一次检索即完成「建新表 → 回填 → 原子切换」。
		got := searchMessageIDs(t, s, "数据库")
		assert.Equal(t, []string{"m1", "m4"}, got, "重建后中文检索结果错误")

		var sourceCount int64
		require.NoError(t, s.gdb.Raw("SELECT count(*) FROM mai_messages").Scan(&sourceCount).Error)
		assert.Equal(t, int64(len(ftsCJKCorpus)), sourceCount, "重建后源消息条数发生变化")

		var indexCount int64
		require.NoError(t, s.gdb.Raw("SELECT count(*) FROM "+ftsTableName).Scan(&indexCount).Error)
		assert.Equal(t, sourceCount, indexCount, "重建后 FTS 索引条数与源表不一致")

		var storedSQL string
		require.NoError(t, s.gdb.Raw("SELECT sql FROM sqlite_master WHERE type='table' AND name=?", ftsTableName).Scan(&storedSQL).Error)
		assert.True(t, isCurrentFTSSQL(storedSQL), "重建后仍不是当前 FTS 格式: %s", storedSQL)
	})
}

// createLegacyFTS5 建一张旧口径 FTS 表，模拟既有库。
func createLegacyFTS5(t *testing.T, gdb *gorm.DB) {
	t.Helper()
	require.NoError(t, gdb.Exec(
		`CREATE VIRTUAL TABLE mai_messages_fts USING fts5(processed_plain_text, content='mai_messages', content_rowid='id')`,
	).Error, "创建旧口径 FTS 表失败")
}
