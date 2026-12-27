package notes

// Count 与 List 的口径一致性测试（notes.go）。
//
// 一致性很重要：界面上写「共 N 条笔记」、点进去却列出 M 条，
// 用户会以为数据丢了；而这里 N > M 的原因是**能知道 ≠ 能说出口**
// （两轴模型），必须有意识地区分，不能是 bug。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/visibility"
)

// TestCountMatchesList 验证 Count 与 List 的口径一致。
func TestCountMatchesList(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	// 公开笔记：任何场合都能知道。
	_, err := s.AddScoped(ctx, KindFact, "公开笔记", "", visibility.ScopePublic, "", 3)
	require.NoError(t, err)
	// 绑定到具体会话的笔记：agent 心里知道。
	_, err = s.AddScoped(ctx, KindFact, "会话笔记", "s1", visibility.ScopeSession, "", 3)
	require.NoError(t, err)
	// 私密笔记：同样绑定到会话，agent 心里知道。
	_, err = s.AddScoped(ctx, KindFact, "私密笔记", "s2", visibility.ScopePrivate, "", 3)
	require.NoError(t, err)
	// 没有归属会话的绑定型笔记：既不被 List 也不被 Search 返回 → 也不该计数。
	_, err = s.AddScoped(ctx, KindFact, "无归属笔记", "", visibility.ScopeSession, "", 3)
	require.NoError(t, err)

	count, err := s.Count(ctx)
	require.NoError(t, err)
	rows, err := s.List(ctx, ListOptions{Limit: 50})
	require.NoError(t, err)

	assert.Equal(t, int64(len(rows)), count,
		"Count 与 List 口径必须一致（无归属的绑定型笔记两边都不算）")
	assert.Equal(t, int64(3), count)
}

// TestCountExcludesArchived 验证已归档笔记不计入。
func TestCountExcludesArchived(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	id, err := s.AddScoped(ctx, KindFact, "会被归档的笔记", "", visibility.ScopePublic, "", 3)
	require.NoError(t, err)
	// Delete 是软删（标记 archived）。
	deleted, err := s.Delete(ctx, id)
	require.NoError(t, err)
	require.True(t, deleted)

	count, err := s.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), count)

	rows, err := s.List(ctx, ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, rows)
}

// TestEnforceVisibilityShrinksListButNotCount 验证强制可引用模式会缩小列表。
//
// 这是**有意**的差异：Count 统计的是「agent 知道的笔记」，
// 不带场合；EnforceVisibility 过滤掉的是「当前场合说不出口的笔记」。
// 两者口径不同是对的，但必须都被明确记录下来。
func TestEnforceVisibilityShrinksListButNotCount(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddScoped(ctx, KindFact, "公开笔记", "", visibility.ScopePublic, "", 3)
	require.NoError(t, err)
	_, err = s.AddScoped(ctx, KindFact, "私密笔记", "s1", visibility.ScopePrivate, "", 3)
	require.NoError(t, err)

	groupAud := visibility.Audience{IsGroup: true, SessionID: "g1", UserID: "u1"}

	all, err := s.List(ctx, ListOptions{Audience: groupAud, Limit: 50})
	require.NoError(t, err)
	assert.Len(t, all, 2, "不强制时应返回 agent 知道的全部笔记")

	quotable, err := s.List(ctx, ListOptions{Audience: groupAud, Limit: 50, EnforceVisibility: true})
	require.NoError(t, err)
	assert.Len(t, quotable, 1, "群里只应留下能说出口的笔记")
	assert.Equal(t, "公开笔记", quotable[0].Content)

	count, err := s.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(2), count, "Count 统计的是「知道的」，不受场合过滤影响")
}

// TestCountMatchesListForMultipleAudiences 验证多个场合下口径都一致。
func TestCountMatchesListForMultipleAudiences(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddScoped(ctx, KindFact, "公开笔记", "", visibility.ScopePublic, "", 3)
	require.NoError(t, err)
	_, err = s.AddScoped(ctx, KindFact, "会话笔记", "s1", visibility.ScopeSession, "", 3)
	require.NoError(t, err)

	count, err := s.Count(ctx)
	require.NoError(t, err)

	audiences := []visibility.Audience{
		{},
		{SessionID: "s1", UserID: "u1"},
		{SessionID: "s2", UserID: "u2"},
		{IsGroup: true, SessionID: "g1", UserID: "u1"},
	}
	for _, aud := range audiences {
		rows, err := s.List(ctx, ListOptions{Audience: aud, Limit: 50})
		require.NoError(t, err)
		assert.Equal(t, count, int64(len(rows)), "场合 %v 下 Count 与 List 不一致", aud)
	}
}
