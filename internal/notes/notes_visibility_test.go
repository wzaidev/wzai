package notes

// 笔记的「列」与「搜」两条读取路径在可见域上的**一致性**回归测试（notes.go）。
//
// 这是 pkg/agent 里已经出现过的那一类缺陷（list 与 search 口径分叉），
// 在 notes 层同样存在：
//   - List 在「显式传入的场合是零值」时会回退到 ctx 里的场合，
//     而 Search 收到显式传入的零值场合时**不**回退 ——
//     于是同一次调用里，「列」出来的一条私密笔记显示为「可引用」，
//     「搜」出来的同一条私密笔记显示为「不可引用」。
//     同一条笔记在两个入口有两种答案，守嘴模型就自相矛盾了。
//   - Search 没有「只要可引用」的开关，而 List 有 EnforceVisibility ——
//     于是调用方在检索路径上无法执行与列表路径相同的过滤。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/visibility"
)

// TestNotesSearchAndListAgreeOnVisibility 验证「搜」与「列」两条路径
// 对可见域的判定**完全一致**。
//
// 语料：一条 alice 的私密笔记、一条 bob 的私密笔记、一条公开笔记、
// 一条群会话笔记。逐一核对每个场合下两条路径给出的
// （命中集合、Quotable 标注）是否一致。
func TestNotesSearchAndListAgreeOnVisibility(t *testing.T) {
	ctx := context.Background()

	// 每个用例一份干净的库（notes 包共用 db.OpenAt 的进程级单例）。
	s := newTestService(t)

	aliceID, err := s.AddOwned(ctx, KindFact, "企鹅喜欢在夜里写代码", "dm-alice", "u-alice",
		visibility.ScopePrivate, "", 4)
	require.NoError(t, err)
	bobID, err := s.AddOwned(ctx, KindFact, "企鹅的体检结果", "dm-bob", "u-bob",
		visibility.ScopePrivate, "", 4)
	require.NoError(t, err)
	publicID, err := s.AddScoped(ctx, KindFact, "企鹅公开的爱好", "", visibility.ScopePublic, "", 3)
	require.NoError(t, err)
	groupID, err := s.AddScoped(ctx, KindFact, "企鹅在群里说的悄悄话", "group-1",
		visibility.ScopeSession, "", 3)
	require.NoError(t, err)

	// 各种场合，含 alice 的私聊、bob 的私聊、群聊、以及「没有场合」。
	audiences := []struct {
		name string
		aud  visibility.Audience
	}{
		{"alice 的私聊", visibility.Audience{IsGroup: false, SessionID: "dm-alice", UserID: "u-alice"}},
		{"bob 的私聊", visibility.Audience{IsGroup: false, SessionID: "dm-bob", UserID: "u-bob"}},
		{"群聊", visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "u-alice"}},
		{"没有场合", visibility.Audience{}},
	}

	for _, tc := range audiences {
		t.Run(tc.name, func(t *testing.T) {
			// 关键：显式传入零值场合时，两条路径都应回退到 ctx 里的场合，
			// 结果必须一致。
			for _, useCtxAudience := range []bool{false, true} {
				var c context.Context = ctx
				if useCtxAudience {
					c = visibility.WithAudience(ctx, tc.aud)
				}

				listRows, err := s.List(c, ListOptions{Audience: tc.aud, Limit: 50})
				require.NoError(t, err)
				searchRows, err := s.Search(c, "企鹅", 50, tc.aud)
				require.NoError(t, err)

				listQ := quotableByID(listRows)
				searchQ := quotableByID(searchRows)

				// 命中集合必须一致（Search 按关键词命中全部语料）。
				assert.Equal(t, listQ, searchQ,
					"「列」与「搜」对场合 %v 的命中集合/可引用标注不一致（ctx带场合=%v）：列=%v 搜=%v",
					tc.aud, useCtxAudience, listQ, searchQ)
			}
		})
	}

	// 具体的可见性期望：私密笔记只在本段私聊里可引用，公开笔记处处可引用。
	aliceAud := visibility.Audience{IsGroup: false, SessionID: "dm-alice", UserID: "u-alice"}
	bobAud := visibility.Audience{IsGroup: false, SessionID: "dm-bob", UserID: "u-bob"}
	groupAud := visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "u-alice"}

	t.Run("私密笔记只对本段私聊可引用", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			aud          visibility.Audience
			wantQuotable bool
		}{
			{"在 alice 的私聊里", aliceAud, true},
			{"在 bob 的私聊里", bobAud, false},
			{"在群里", groupAud, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// 两条路径都必须给出同一个答案。
				listRows, err := s.List(ctx, ListOptions{Audience: tc.aud, Limit: 50})
				require.NoError(t, err)
				searchRows, err := s.Search(ctx, "企鹅", 50, tc.aud)
				require.NoError(t, err)

				listNote, ok := findByID(listRows, aliceID)
				require.True(t, ok, "「列」应能召回 alice 的私密笔记（不失忆）")
				searchNote, ok := findByID(searchRows, aliceID)
				require.True(t, ok, "「搜」应能召回 alice 的私密笔记（不失忆）")

				assert.Equal(t, listNote.Quotable, searchNote.Quotable,
					"两条路径对同一条私密笔记的可引用标注不一致")
				assert.Equal(t, tc.wantQuotable, listNote.Quotable,
					"私密笔记在场合 %v 的可引用性应为 %v", tc.aud, tc.wantQuotable)

				// 别人的私密笔记：只有在自己的私聊里才可引用。
				bobNote, ok := findByID(listRows, bobID)
				require.True(t, ok)
				assert.Equal(t, tc.aud.SessionID == "dm-bob", bobNote.Quotable,
					"bob 的私密笔记只有在 bob 自己的私聊里才可引用")
			})
		}
	})

	t.Run("公开笔记处处可引用", func(t *testing.T) {
		for _, aud := range []visibility.Audience{aliceAud, bobAud, groupAud, {}} {
			listRows, err := s.List(ctx, ListOptions{Audience: aud, Limit: 50})
			require.NoError(t, err)
			searchRows, err := s.Search(ctx, "企鹅", 50, aud)
			require.NoError(t, err)

			listNote, ok := findByID(listRows, publicID)
			require.True(t, ok, "公开笔记应始终可召回")
			searchNote, ok := findByID(searchRows, publicID)
			require.True(t, ok, "公开笔记应始终可召回")
			assert.True(t, listNote.Quotable, "公开笔记在列表路径应处处可引用")
			assert.True(t, searchNote.Quotable, "公开笔记在检索路径应处处可引用")
		}
	})

	t.Run("会话笔记只在所属会话可引用", func(t *testing.T) {
		listRows, err := s.List(ctx, ListOptions{Audience: groupAud, Limit: 50})
		require.NoError(t, err)
		searchRows, err := s.Search(ctx, "企鹅", 50, groupAud)
		require.NoError(t, err)

		listNote, ok := findByID(listRows, groupID)
		require.True(t, ok)
		searchNote, ok := findByID(searchRows, groupID)
		require.True(t, ok)
		assert.True(t, listNote.Quotable, "本群会话笔记在列表路径应可引用")
		assert.True(t, searchNote.Quotable, "本群会话笔记在检索路径应可引用")
	})
}

// TestNotesRespectQuotableFlag 验证「知道但不能说」的两轴语义：
// 非可引用的笔记**必须被召回**（不失忆），但被标记为 Quotable=false；
// 而调用方强制「只要可引用」时，它必须被过滤掉。
func TestNotesRespectQuotableFlag(t *testing.T) {
	ctx := context.Background()
	s := newTestService(t)

	// 群聊场合：一条公开笔记（可说）+ 一条私密笔记（知道但不能说）。
	_, err := s.AddScoped(ctx, KindFact, "企鹅公开的爱好", "", visibility.ScopePublic, "", 3)
	require.NoError(t, err)
	privateID, err := s.AddOwned(ctx, KindFact, "企鹅的体检结果", "dm-alice", "u-alice",
		visibility.ScopePrivate, "", 4)
	require.NoError(t, err)

	groupAud := visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "u-alice"}

	t.Run("默认模式：召回但标记为不可引用", func(t *testing.T) {
		rows, err := s.List(ctx, ListOptions{Audience: groupAud, Limit: 50})
		require.NoError(t, err)
		require.Len(t, rows, 2, "两条都应被召回（不失忆）")

		private, ok := findByID(rows, privateID)
		require.True(t, ok, "私密笔记必须被召回（agent 要知道它存在）")
		assert.False(t, private.Quotable, "私密笔记在群里必须标成不可引用")
		assert.Equal(t, string(visibility.ScopePrivate), private.Scope,
			"可见域应原样带出，调用方才知道为什么不能说")
		assert.NotEmpty(t, private.Content, "内容仍然保留 —— agent 心里要知道")
	})

	t.Run("检索路径同样召回但标记为不可引用", func(t *testing.T) {
		rows, err := s.Search(ctx, "企鹅", 50, groupAud)
		require.NoError(t, err)
		require.Len(t, rows, 2, "检索路径也应召回两条（不失忆）")

		private, ok := findByID(rows, privateID)
		require.True(t, ok, "私密笔记必须被召回（agent 要知道它存在）")
		assert.False(t, private.Quotable, "检索路径也必须标成不可引用")
	})

	t.Run("强制可引用时：不可引用的笔记被过滤掉", func(t *testing.T) {
		rows, err := s.List(ctx, ListOptions{Audience: groupAud, Limit: 50, EnforceVisibility: true})
		require.NoError(t, err)
		require.Len(t, rows, 1, "强制可引用时应只剩可说的那条")
		_, ok := findByID(rows, privateID)
		assert.False(t, ok, "不可引用的笔记必须被过滤掉")
		for _, r := range rows {
			assert.True(t, r.Quotable, "强制模式下返回的笔记必须都可引用")
		}
	})

	t.Run("检索路径也必须能强制只要可引用的", func(t *testing.T) {
		// 检索路径此前没有这个开关（List 有 EnforceVisibility），
		// 于是调用方无法在检索时执行与列表相同的过滤 ——
		// 同一个「只要能说的」语义，两条路径给不了同一个答案。
		rows, err := s.SearchWithOptions(ctx, "企鹅", SearchOptions{
			Audience:          groupAud,
			Limit:             50,
			EnforceVisibility: true,
		})
		require.NoError(t, err)
		require.Len(t, rows, 1, "强制可引用时应只剩可说的那条")
		_, ok := findByID(rows, privateID)
		assert.False(t, ok, "不可引用的笔记必须被过滤掉")
		for _, r := range rows {
			assert.True(t, r.Quotable, "强制模式下返回的笔记必须都可引用")
		}
	})

	t.Run("转成记忆命中时保留不可引用标记", func(t *testing.T) {
		rows, err := s.Search(ctx, "企鹅", 50, groupAud)
		require.NoError(t, err)

		hits := ToMemoryHits(rows)
		require.Len(t, hits, 2)
		for _, h := range hits {
			if h.ID == "note:"+itoa(privateID) {
				assert.False(t, h.Quotable, "注入给模型的命中必须保留不可引用标记")
			}
		}
	})
}

// quotableByID 把笔记列表转成 id -> 可引用标注的映射（便于比较两条路径）。
func quotableByID(rows []db.Note) map[uint]bool {
	out := make(map[uint]bool, len(rows))
	for _, r := range rows {
		out[r.ID] = r.Quotable
	}
	return out
}

// findByID 在笔记列表里按 id 查找。
func findByID(rows []db.Note, id uint) (db.Note, bool) {
	for _, r := range rows {
		if r.ID == id {
			return r, true
		}
	}
	return db.Note{}, false
}

// itoa 把 uint 转成字符串（避免引入 strconv 只为一个地方）。
func itoa(v uint) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
