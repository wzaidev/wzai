package notes

// 守嘴机制在笔记层的单元测试（两轴模型：知道 ≠ 能说）。
//
// 语义：
//   - private 笔记在群里**仍然会被检索到**（agent 心里要知道，不失忆）；
//   - 但它的 Quotable=false —— 回复里不能复述原文；
//   - 归属人（OwnerUserID）决定这是“你的私事”还是“别人的私事”。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/visibility"
)

// TestNotesPrivateKnownButNotQuotableInGroup 验证核心语义：群里知道但不能说。
func TestNotesPrivateKnownButNotQuotableInGroup(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddScoped(ctx, KindFact, "他下周要离职", "dm-alice", visibility.ScopePrivate, "私事", 4)
	require.NoError(t, err)
	_, err = s.AddScoped(ctx, KindFact, "群里在讨论周报", "group-1", visibility.ScopeSession, "工作", 3)
	require.NoError(t, err)

	groupAud := visibility.Audience{IsGroup: true, SessionID: "group-1"}

	// 群聊检索“离职”：能找到（不失忆），但不可引用。
	hits, err := s.Search(ctx, "离职", 10, groupAud)
	require.NoError(t, err)
	require.Len(t, hits, 1, "群聊应能检索到私聊笔记（不失忆）")
	assert.False(t, hits[0].Quotable, "群聊里私聊笔记不可引用")
	assert.Equal(t, string(visibility.ScopePrivate), hits[0].Scope)

	// 群聊检索“周报”：本群会话笔记，可引用。
	hits, err = s.Search(ctx, "周报", 10, groupAud)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.True(t, hits[0].Quotable, "本群会话笔记应可引用")
}

// TestNotesPrivateQuotableInOwnDM 验证私聊里可引用。
func TestNotesPrivateQuotableInOwnDM(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddScoped(ctx, KindFact, "他下周要离职", "dm-alice", visibility.ScopePrivate, "", 4)
	require.NoError(t, err)

	dmAud := visibility.Audience{IsGroup: false, SessionID: "dm-alice"}
	hits, err := s.Search(ctx, "离职", 10, dmAud)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.True(t, hits[0].Quotable, "私聊里应可引用")
}

// TestNotesSessionScopeNotQuotableElsewhere 验证会话笔记在别的群不可引用。
func TestNotesSessionScopeNotQuotableElsewhere(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddScoped(ctx, KindFact, "A 群在讨论裁员", "group-1", visibility.ScopeSession, "", 3)
	require.NoError(t, err)

	group2Aud := visibility.Audience{IsGroup: true, SessionID: "group-2"}
	hits, err := s.Search(ctx, "裁员", 10, group2Aud)
	require.NoError(t, err)
	require.Len(t, hits, 1, "别的群也应知道这件事存在")
	assert.False(t, hits[0].Quotable, "别的群不可引用本群笔记")
}

// TestNotesPublicAlwaysQuotable 验证公开笔记处处可引用。
func TestNotesPublicAlwaysQuotable(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddScoped(ctx, KindFact, "机器人喜欢猫", "", visibility.ScopePublic, "", 2)
	require.NoError(t, err)

	for _, aud := range []visibility.Audience{
		{IsGroup: true, SessionID: "group-1"},
		{IsGroup: false, SessionID: "dm-alice"},
	} {
		hits, err := s.Search(ctx, "猫", 10, aud)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.True(t, hits[0].Quotable, "公开笔记应处处可引用")
	}
}

// TestNotesOwnerRecorded 验证归属人被记录（“这是谁的私事”）。
func TestNotesOwnerRecorded(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	id, err := s.AddOwned(ctx, KindFact, "他下周要离职", "dm-alice", "u-alice",
		visibility.ScopePrivate, "", 4)
	require.NoError(t, err)

	note, err := s.Get(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "u-alice", note.OwnerUserID)
}

// TestNotesAccessOwnDistinguishesWhoseSecret 验证归属判定区分“你的/别人的”私事。
func TestNotesAccessOwnDistinguishesWhoseSecret(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddOwned(ctx, KindFact, "他下周要离职", "dm-alice", "u-alice",
		visibility.ScopePrivate, "", 4)
	require.NoError(t, err)

	// 本人问起：知道、不可引用、但属于自己。
	ownAud := visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "u-alice"}
	hits, err := s.Search(ctx, "离职", 10, ownAud)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.False(t, hits[0].Quotable)
	assert.Equal(t, "u-alice", hits[0].OwnerUserID)

	// 别人问起：归属人不是他。
	otherAud := visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "u-bob"}
	hits, err = s.Search(ctx, "离职", 10, otherAud)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.False(t, hits[0].Quotable)
	assert.NotEqual(t, hits[0].OwnerUserID, otherAud.UserID)
}

// TestAddScopedRequiresSessionForPrivate 验证私密笔记必须绑定会话。
func TestAddScopedRequiresSessionForPrivate(t *testing.T) {
	s := newTestService(t)
	_, err := s.AddScoped(context.Background(), KindFact, "无归属私密内容", "", visibility.ScopePrivate, "", 3)
	require.Error(t, err, "私密笔记必须绑定会话")
}

// TestAddDefaultsScopeBySession 验证旧接口按 sessionID 推断可见域。
func TestAddDefaultsScopeBySession(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	id, err := s.Add(ctx, KindFact, "带会话的笔记", "sess1", "", 3)
	require.NoError(t, err)
	note, err := s.Get(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, string(visibility.ScopeSession), note.Scope)

	id, err = s.Add(ctx, KindFact, "全局笔记", "", "", 3)
	require.NoError(t, err)
	note, err = s.Get(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, string(visibility.ScopePublic), note.Scope)
}

// TestSearchAsMemoryCarriesQuotable 验证记忆召回路径同样带可引用标记。
func TestSearchAsMemoryCarriesQuotable(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.AddScoped(ctx, KindFact, "他下周要离职", "dm-alice", visibility.ScopePrivate, "", 4)
	require.NoError(t, err)

	groupAud := visibility.Audience{IsGroup: true, SessionID: "group-1"}
	hits := s.SearchAsMemory(ctx, "离职", 5, groupAud)
	require.Len(t, hits, 1, "群聊召回应包含（不失忆）")
	assert.False(t, hits[0].Quotable, "但不可引用")

	dmAud := visibility.Audience{IsGroup: false, SessionID: "dm-alice"}
	hits = s.SearchAsMemory(ctx, "离职", 5, dmAud)
	require.Len(t, hits, 1)
	assert.True(t, hits[0].Quotable, "私聊里可引用")
}
