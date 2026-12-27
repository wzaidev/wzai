package sessionsearch

// 跨会话检索的排序与可见性回归测试：
//   - 排序必须由「相关性」驱动，而不是由时间戳或文档顺序驱动；
//   - 可见性必须真正生效：当前场合看不到的会话（别人的私聊）不能被捞出来。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/visibility"
)

// rankingQuery 是排序测试用的检索词。
//
// 选它是因为它同时满足两条路径的分词要求：
//   - LIKE/BM25 路径按字符切 CJK（数/据/库）；
//   - FTS5 路径按 unicode61 切，索引里存的是「数据库」这个整词，
//     所以查询词必须与索引里的词**完全一致**才能命中。
const rankingQuery = "数据库"

// newRankingDB 建立含三个群会话与三个私聊会话的测试库。
//
// 群会话（用于排序测试）：
//   - sA：命中词出现 5 次，正文最长，但时间戳**最早**；
//   - sB：命中词出现 1 次，正文最短，时间戳**较晚**；
//   - sC：完全不含命中词。
//
// 关键设计：相关性顺序（sA > sB）与时间戳顺序（sB > sA）**相反**，
// 于是「按相关性排序」与「按时间倒序排序」必然给出不同结果 ——
// 用时间戳倒序的实现会被这个语料抓住。
//
// 私聊会话（用于可见性测试）：
//   - dm-alice-1 / dm-alice-2：alice 的私聊（当前私聊对象是 alice）；
//   - dm-bob-1：bob 的私聊（**别人**的私事，绝不能出现在 alice 的私聊检索里）。
func newRankingDB(t *testing.T) *Searcher {
	t.Helper()
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "ranking.db"))
	require.NoError(t, err, "打开测试数据库失败")
	t.Cleanup(func() { _ = db.Close() })

	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	groupA, groupB, groupC := "gA", "gB", "gC"
	rows := []db.Message{
		// sA：命中 5 次 → 相关性最高；时间戳最早。
		{MessageID: "mA", Timestamp: base.Add(1 * time.Hour), Platform: "onebot", UserID: "u1",
			UserNickname: "alice", GroupID: &groupA,
			SessionID: "sA", ProcessedPlainText: strPtr("数据库 数据库 数据库 数据库 数据库")},
		// sB：命中 1 次 → 相关性最低；时间戳较晚。
		{MessageID: "mB", Timestamp: base.Add(2 * time.Hour), Platform: "onebot", UserID: "u2",
			UserNickname: "bob", GroupID: &groupB,
			SessionID: "sB", ProcessedPlainText: strPtr("数据库")},
		// sC：不含命中词。
		{MessageID: "mC", Timestamp: base.Add(3 * time.Hour), Platform: "onebot", UserID: "u3",
			UserNickname: "carol", GroupID: &groupC,
			SessionID: "sC", ProcessedPlainText: strPtr("今天天气不错")},
		// alice 的两个私聊。
		{MessageID: "da1", Timestamp: base.Add(4 * time.Hour), Platform: "onebot", UserID: "u1",
			UserNickname: "alice",
			SessionID:    "dm-alice-1", ProcessedPlainText: strPtr("私聊里提到过数据库的方案")},
		{MessageID: "da2", Timestamp: base.Add(5 * time.Hour), Platform: "onebot", UserID: "u1",
			UserNickname: "alice",
			SessionID:    "dm-alice-2", ProcessedPlainText: strPtr("数据库 后续补充")},
		// bob 的私聊 —— 别人的私事。
		{MessageID: "db1", Timestamp: base.Add(6 * time.Hour), Platform: "onebot", UserID: "u2",
			UserNickname: "bob",
			SessionID:    "dm-bob-1", ProcessedPlainText: strPtr("数据库 这是 bob 的私事")},
	}
	for i := range rows {
		require.NoError(t, gdb.Create(&rows[i]).Error, "写入样本消息失败")
	}
	return New(gdb)
}

// enableFTS5 建立并填充 mai_messages_fts 虚拟表，让检索走 FTS5 快路径。
//
// 生产环境目前没有创建这张表（由 internal/db 负责，不在本包范围内），
// 但只要它存在，检索就会走 FTS5 路径 —— 所以这条路径必须与
// LIKE/BM25 路径给出一致的相关性排序。
func enableFTS5(t *testing.T, gdb *gorm.DB) {
	t.Helper()
	require.NoError(t, gdb.Exec(
		`CREATE VIRTUAL TABLE mai_messages_fts USING fts5(processed_plain_text, content='mai_messages', content_rowid='id')`,
	).Error, "创建 FTS5 表失败")

	var rows []db.Message
	require.NoError(t, gdb.Find(&rows).Error, "读取消息失败")
	for i := range rows {
		require.NoError(t, gdb.Exec(
			"INSERT INTO mai_messages_fts(rowid, processed_plain_text) VALUES (?, ?)",
			rows[i].ID, *rows[i].ProcessedPlainText,
		).Error, "写入 FTS5 索引失败")
	}
}

// TestSessionSearchRanksByRelevance 验证跨会话检索按**相关性**排序。
//
// 具体断言：
//  1. 命中查询词的会话被召回，不命中的不出现；
//  2. 分数按降序排列（分数必须真的区分开相关性，而不是全都是同一个常数）；
//  3. 相关性最高的会话排在最前 —— 即使它的时间戳更早、
//     插入顺序更靠前（用例会抓住「退化成按 timestamp DESC 排序」的实现）。
//
// 用例是表驱动的：每条用例给出一组查询词与期望命中的会话集合。
func TestSessionSearchRanksByRelevance(t *testing.T) {
	// fts5 表示是否启用 FTS5 快路径。
	// 两条路径必须给出一致的相关性排序。
	paths := []struct {
		name string
		fts5 bool
	}{
		{name: "LIKE+BM25 路径", fts5: false},
		{name: "FTS5 路径", fts5: true},
	}

	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			t.Run("表驱动: 命中集合与分数", func(t *testing.T) {
				tests := []struct {
					name string
					// query 是检索词。
					query string
					// wantSessions 是期望命中的会话集合（顺序不作要求）。
					wantSessions []string
					// absentSessions 是期望**不出现**的会话。
					absentSessions []string
				}{
					{
						name:           "命中查询词的会话被召回，不命中的不出现",
						query:          rankingQuery,
						wantSessions:   []string{"sA", "sB"},
						absentSessions: []string{"sC"},
					},
					{
						name:           "不存在的词不召回任何群会话",
						query:          "完全不存在的词",
						wantSessions:   nil,
						absentSessions: []string{"sA", "sB", "sC"},
					},
				}

				for _, tt := range tests {
					t.Run(tt.name, func(t *testing.T) {
						s := newRankingDB(t)
						if path.fts5 {
							enableFTS5(t, s.gdb)
						}
						hits, err := s.Search(context.Background(), tt.query, Options{
							Limit:    10,
							Audience: visibility.Audience{IsGroup: true, SessionID: "sA"},
						})
						require.NoError(t, err, "检索失败")

						gotSessions := make(map[string]bool, len(hits))
						for _, h := range hits {
							gotSessions[h.SessionID] = true
						}
						for _, want := range tt.wantSessions {
							assert.True(t, gotSessions[want], "应召回会话 %q", want)
						}
						for _, absent := range tt.absentSessions {
							assert.False(t, gotSessions[absent], "不应召回会话 %q", absent)
						}

						// 分数必须按降序排列（结果按相关性排序的基本保证）。
						for i := 1; i < len(hits); i++ {
							assert.GreaterOrEqual(t, hits[i-1].Score, hits[i].Score,
								"结果应按分数降序: %v", scoresOf(hits))
						}

						// 分数必须真的区分开相关性：如果全都是同一个常数，
						// 那么「按相关性排序」就退化成了「按插入顺序排序」。
						if len(tt.wantSessions) > 1 {
							assert.Greater(t, maxScore(hits), minScore(hits),
								"不同相关性的命中应有不同分数，实际全为 %v", scoresOf(hits))
						}
					})
				}
			})

			// 排序不得依赖「会话在库里的插入顺序 / 时间戳」。
			//
			// sA 命中 5 次（相关性最高）但时间戳最早；
			// sB 只命中 1 次但时间戳较晚。
			// 按相关性排 → sA 在前；按 timestamp DESC 排 → sB 在前。
			t.Run("排序由相关性驱动而非时间戳", func(t *testing.T) {
				s := newRankingDB(t)
				if path.fts5 {
					enableFTS5(t, s.gdb)
				}
				hits, err := s.Search(context.Background(), rankingQuery, Options{
					Limit:    10,
					Audience: visibility.Audience{IsGroup: true, SessionID: "sA"},
				})
				require.NoError(t, err, "检索失败")
				require.Len(t, hits, 2, "应命中 sA 与 sB")

				assert.Equal(t, "sA", hits[0].SessionID,
					"命中次数更多的会话应排在前面（相关性排序），实际顺序: %v", sessionsOf(hits))
				assert.Equal(t, "sB", hits[1].SessionID)
				assert.Greater(t, hits[0].Score, hits[1].Score,
					"相关性更高的会话分数应更高")
			})
		})
	}
}

// TestSessionSearchExcludesInvisibleSessions 验证跨会话检索遵守可见性规则：
// 当前私聊场合**看不到**的会话（别人的私聊）不能被返回。
//
// 核心场景：alice 在私聊里问「我上次私聊跟你说的数据库方案呢」。
// 检索应该召回 alice 自己的私聊，但绝不能把 bob 的私聊原文捞出来 ——
// 那等于绕过守嘴机制，把别人的私事直接塞给模型。
//
// 同样地，群聊场合不能召回私聊来源的消息。
func TestSessionSearchExcludesInvisibleSessions(t *testing.T) {
	paths := []struct {
		name string
		fts5 bool
	}{
		{name: "LIKE+BM25 路径", fts5: false},
		{name: "FTS5 路径", fts5: true},
	}

	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			t.Run("私聊场合不返回别人的私聊", func(t *testing.T) {
				s := newRankingDB(t)
				if path.fts5 {
					enableFTS5(t, s.gdb)
				}
				hits, err := s.Search(context.Background(), rankingQuery, Options{
					Limit: 10,
					Audience: visibility.Audience{
						IsGroup:   false,
						SessionID: "dm-alice-1",
						UserID:    "u1",
					},
				})
				require.NoError(t, err, "检索失败")
				require.NotEmpty(t, hits, "应能召回自己的私聊消息")

				for _, h := range hits {
					assert.NotEqual(t, "dm-bob-1", h.SessionID,
						"私聊场合不应召回别人的私聊（守嘴机制）")
					assert.NotEqual(t, "u2", h.UserID,
						"私聊场合不应召回其它用户的私聊消息")
				}

				// alice 自己的私聊必须能被召回（否则跨会话检索就没有意义了）。
				gotOwn := false
				for _, h := range hits {
					if h.SessionID == "dm-alice-1" || h.SessionID == "dm-alice-2" {
						gotOwn = true
					}
				}
				assert.True(t, gotOwn, "应能召回自己的私聊消息，实际: %v", sessionsOf(hits))
			})

			t.Run("群聊场合不返回任何私聊来源", func(t *testing.T) {
				s := newRankingDB(t)
				if path.fts5 {
					enableFTS5(t, s.gdb)
				}
				hits, err := s.Search(context.Background(), rankingQuery, Options{
					Limit:    10,
					Audience: visibility.Audience{IsGroup: true, SessionID: "sA", UserID: "u1"},
				})
				require.NoError(t, err, "检索失败")

				for _, h := range hits {
					assert.NotEqual(t, "dm-alice-1", h.SessionID, "群聊不应召回私聊消息")
					assert.NotEqual(t, "dm-alice-2", h.SessionID, "群聊不应召回私聊消息")
					assert.NotEqual(t, "dm-bob-1", h.SessionID, "群聊不应召回私聊消息")
					assert.NotEmpty(t, h.GroupID, "群聊场合只应返回群来源的消息")
				}
			})

			t.Run("无场合信息时保守地不放行", func(t *testing.T) {
				s := newRankingDB(t)
				if path.fts5 {
					enableFTS5(t, s.gdb)
				}
				hits, err := s.Search(context.Background(), rankingQuery, Options{Limit: 10})
				require.NoError(t, err, "检索失败")
				assert.Empty(t, hits, "无场合信息时不应放行任何消息")
			})
		})
	}
}

// 辅助函数

// sessionsOf 提取命中列表的会话 ID。
func sessionsOf(hits []Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.SessionID)
	}
	return out
}

// scoresOf 提取命中列表的分数。
func scoresOf(hits []Hit) []float64 {
	out := make([]float64, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Score)
	}
	return out
}

// maxScore 返回最高分（空列表返回 0）。
func maxScore(hits []Hit) float64 {
	best := 0.0
	for _, h := range hits {
		if h.Score > best {
			best = h.Score
		}
	}
	return best
}

// minScore 返回最低分（空列表返回 0）。
func minScore(hits []Hit) float64 {
	worst := 0.0
	for i, h := range hits {
		if i == 0 || h.Score < worst {
			worst = h.Score
		}
	}
	return worst
}
