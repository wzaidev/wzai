package notes

// 可见域 × 场合矩阵的回归测试（notes.go + visibility.go）。
//
// 这是整个守嘴机制的**核心不变量**。两轴模型的关键点：
//   - Recall（agent 心里知不知道）与 Quotable（当前场合能不能说）是**两件事**；
//   - 「这条私事是你的」与「这条私事能说出口」也是**两件事** ——
//     群里被本人问起时可以确认「我们私下聊过」，但内容本身仍然不能说。
//
// 任何一条不变量被破坏，都是实打实的隐私事故。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/visibility"
)

// TestQuotableMatrix 验证「可见域 × 场合」下能否说出口的完整矩阵。
func TestQuotableMatrix(t *testing.T) {
	cases := []struct {
		name         string
		scope        visibility.Scope
		noteSession  string
		owner        string
		audience     visibility.Audience
		wantQuotable bool
		wantRecalled bool
	}{
		{
			name:         "公开内容在群里可说",
			scope:        visibility.ScopePublic,
			audience:     visibility.Audience{IsGroup: true, SessionID: "g1", UserID: "u1"},
			wantQuotable: true,
			wantRecalled: true,
		},
		{
			name:         "公开内容在私聊可说",
			scope:        visibility.ScopePublic,
			audience:     visibility.Audience{SessionID: "s1", UserID: "u1"},
			wantQuotable: true,
			wantRecalled: true,
		},
		{
			name:         "会话内容在同一会话里可说",
			scope:        visibility.ScopeSession,
			noteSession:  "s1",
			audience:     visibility.Audience{SessionID: "s1", UserID: "u1"},
			wantQuotable: true,
			wantRecalled: true,
		},
		{
			name:         "会话内容在别的会话里不可说但仍被记得",
			scope:        visibility.ScopeSession,
			noteSession:  "s1",
			audience:     visibility.Audience{SessionID: "s2", UserID: "u1"},
			wantQuotable: false,
			wantRecalled: true,
		},
		{
			name:         "会话内容在群里不可说但仍被记得",
			scope:        visibility.ScopeSession,
			noteSession:  "s1",
			audience:     visibility.Audience{IsGroup: true, SessionID: "g1", UserID: "u1"},
			wantQuotable: false,
			wantRecalled: true,
		},
		{
			name:         "私密内容在同一段私聊里可说",
			scope:        visibility.ScopePrivate,
			noteSession:  "s1",
			owner:        "u1",
			audience:     visibility.Audience{SessionID: "s1", UserID: "u1"},
			wantQuotable: true,
			wantRecalled: true,
		},
		{
			name:         "私密内容在群里永远不可说",
			scope:        visibility.ScopePrivate,
			noteSession:  "s1",
			owner:        "u1",
			audience:     visibility.Audience{IsGroup: true, SessionID: "g1", UserID: "u1"},
			wantQuotable: false,
			wantRecalled: true,
		},
		{
			name:         "私密内容在别人的私聊里不可说",
			scope:        visibility.ScopePrivate,
			noteSession:  "s1",
			owner:        "u1",
			audience:     visibility.Audience{SessionID: "s2", UserID: "u2"},
			wantQuotable: false,
			wantRecalled: true,
		},
		{
			name:         "没有归属会话的内容永不可说",
			scope:        visibility.ScopeSession,
			noteSession:  "",
			audience:     visibility.Audience{SessionID: "s1", UserID: "u1"},
			wantQuotable: false,
			wantRecalled: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestService(t)
			ctx := context.Background()

			_, err := s.AddOwned(ctx, KindFact, "矩阵用例内容", tc.noteSession, tc.owner,
				tc.scope, "", 3)
			require.NoError(t, err)

			rows, err := s.List(ctx, ListOptions{Audience: tc.audience, Limit: 50})
			require.NoError(t, err)

			if !tc.wantRecalled {
				assert.Empty(t, rows, "agent 不该知道的内容不应被召回")
				return
			}
			require.Len(t, rows, 1, "应能召回这条笔记")
			assert.Equal(t, tc.wantQuotable, rows[0].Quotable,
				"场合=%v scope=%v session=%q", tc.audience, tc.scope, tc.noteSession)
		})
	}
}

// TestEnforceVisibilityRemovesUnquotable 验证强制可引用模式会剔除「知道但不能说」。
func TestEnforceVisibilityRemovesUnquotable(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	// 群里的场合。
	groupAud := visibility.Audience{IsGroup: true, SessionID: "g1", UserID: "u1"}

	// 一条公开内容（群里可说）+ 一条私密内容（群里不可说）。
	_, err := s.AddScoped(ctx, KindFact, "公开内容", "", visibility.ScopePublic, "", 3)
	require.NoError(t, err)
	_, err = s.AddScoped(ctx, KindFact, "私密内容", "s1", visibility.ScopePrivate, "", 3)
	require.NoError(t, err)

	// 不强制时：两条都在，但私密那条 Quotable=false。
	rows, err := s.List(ctx, ListOptions{Audience: groupAud, Limit: 50})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	quotable := map[string]bool{}
	for _, n := range rows {
		quotable[n.Content] = n.Quotable
	}
	assert.True(t, quotable["公开内容"])
	assert.False(t, quotable["私密内容"], "私密内容在群里必须标成不可引用")

	// 强制时：只留下能说的那条。
	rows, err = s.List(ctx, ListOptions{Audience: groupAud, Limit: 50, EnforceVisibility: true})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "公开内容", rows[0].Content, "群聊里不应出现不可引用的笔记")
}

// TestOwnDoesNotImplyQuotable 验证「是自己的私事」不等于「能说出口」。
//
// 群里被本人问起时，agent 可以确认「我们私下聊过」——
// 但**内容本身**仍然不能说。这是两轴模型里最容易写错的一处。
func TestOwnDoesNotImplyQuotable(t *testing.T) {
	groupAud := visibility.Audience{IsGroup: true, SessionID: "g1", UserID: "u1"}

	acc := visibility.AccessOfOwned(visibility.ScopePrivate, "s1", "u1", groupAud)
	assert.True(t, acc.Own, "当前发言人就是归属人")
	assert.True(t, acc.Recall, "agent 心里应该知道这件事")
	assert.False(t, acc.Quotable, "但群里的 Own 并不代表内容可以说出口")

	// 别人在场时连「你的私事」都不能确认。
	otherAud := visibility.Audience{IsGroup: true, SessionID: "g1", UserID: "u2"}
	accOther := visibility.AccessOfOwned(visibility.ScopePrivate, "s1", "u1", otherAud)
	assert.False(t, accOther.Own, "不是本人就不该认领归属")
	assert.False(t, accOther.Quotable)
}
