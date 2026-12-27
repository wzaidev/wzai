package notes

// 笔记计数与 EnforceVisibility 的单元测试。
//
// 覆盖两个此前没有测试、且行为曾经不一致的点：
//   - Count 的口径必须与 List/Search 的 recall 过滤一致；
//   - ListOptions.EnforceVisibility 必须真的把「知道但不能说」的笔记挡掉。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/visibility"
)

// TestCountMatchesRecallFilter 验证 Count 与 List/Search 的 recall 口径一致。
//
// 没有归属的绑定型笔记（scope 非 public 且 session_id 为空）既不会被
// List 返回、也不会被 Search 检索到，因此不计入总数 ——
// 否则界面上显示的「笔记数」会和列表对不上。
func TestCountMatchesRecallFilter(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	// 公开笔记：可召回，计入。
	_, err := s.AddScoped(ctx, KindFact, "公开内容", "", visibility.ScopePublic, "", 3)
	require.NoError(t, err)
	// 绑定了会话的私有笔记：可召回，计入。
	_, err = s.AddScoped(ctx, KindFact, "私聊内容", "dm-alice", visibility.ScopePrivate, "", 3)
	require.NoError(t, err)
	// 脏数据：绑定型可见域但没有任何会话归属 → recall 为 false，不计入。
	err = s.gdb.Create(&db.Note{
		Kind:      string(KindFact),
		Content:   "无归属脏数据",
		Scope:     string(visibility.ScopeSession),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}).Error
	require.NoError(t, err)

	n, err := s.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n, "计数应与 recall 过滤一致")

	// 归档之后不再计入。
	require.NoError(t, s.gdb.Model(&db.Note{}).
		Where("content = ?", "公开内容").
		Update("archived", true).Error)
	n, err = s.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n, "归档笔记不计入")
}

// TestCountIgnoresUnaudiencePrivateNotes 验证 recall 语义下计数不随场合变化。
//
// 两轴模型里，绑定型内容在别的场合**仍然可知道**（否则会显得失忆），
// 所以计数不应该因为当前是群聊就少一条。
func TestCountIgnoresUnaudiencePrivateNotes(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddScoped(ctx, KindFact, "私聊内容", "dm-alice", visibility.ScopePrivate, "", 3)
	require.NoError(t, err)

	groupCtx := visibility.WithAudience(ctx, visibility.Audience{IsGroup: true, SessionID: "group-1"})
	n, err := s.Count(groupCtx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
}

// TestListEnforceVisibility 验证 EnforceVisibility 只返回「能直接说」的笔记。
func TestListEnforceVisibility(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddScoped(ctx, KindFact, "他下周要离职", "dm-alice", visibility.ScopePrivate, "", 4)
	require.NoError(t, err)
	_, err = s.AddScoped(ctx, KindFact, "群里在讨论周报", "group-1", visibility.ScopeSession, "", 3)
	require.NoError(t, err)

	groupAud := visibility.Audience{IsGroup: true, SessionID: "group-1"}

	// 默认（两轴模型）：知道但未必能说 → 两条都在，私聊那条 Quotable=false。
	rows, err := s.List(ctx, ListOptions{Audience: groupAud, Limit: 20})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	quotable := 0
	for _, r := range rows {
		if r.Quotable {
			quotable++
		}
	}
	assert.Equal(t, 1, quotable, "默认模式下只有本群会话笔记可引用")

	// EnforceVisibility：只返回能直接说的。
	rows, err = s.List(ctx, ListOptions{Audience: groupAud, Limit: 20, EnforceVisibility: true})
	require.NoError(t, err)
	require.Len(t, rows, 1, "EnforceVisibility 应挡掉不可引用的笔记")
	assert.Equal(t, "群里在讨论周报", rows[0].Content)
	assert.True(t, rows[0].Quotable)
}
