package visibility

// 场合（Audience）在 context 上的传递与零值语义测试。
//
// 两个重点：
//   1. context 传递必须**无损**：IsGroup / SessionID / UserID 都要原样回来；
//      没有场合时必须明确报告「不存在」，而不是返回一个零值场合。
//   2. 零值场合（IsGroup=false 且 SessionID 为空）**不等于私聊**：
//      它没有会话 ID，因此任何绑定型内容都不可引用——这是防误泄露的关键。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAudienceFromContextRoundTrip 验证场合在 context 上的往返传递。
func TestAudienceFromContextRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		aud  Audience
	}{
		{"群聊场合", Audience{IsGroup: true, SessionID: "group-1", UserID: "u-alice"}},
		{"私聊场合", Audience{IsGroup: false, SessionID: "dm-alice", UserID: "u-alice"}},
		{"只有会话没有说话人", Audience{SessionID: "dm-bob"}},
		{"零值场合", Audience{}},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithAudience(context.Background(), tc.aud)

			got, ok := AudienceFrom(ctx)
			require.True(t, ok, "放入 context 后应能取回场合")
			assert.Equal(t, tc.aud, got, "场合应原样往返")
			assert.Equal(t, tc.aud.IsGroup, got.IsGroup)
			assert.Equal(t, tc.aud.SessionID, got.SessionID)
			assert.Equal(t, tc.aud.UserID, got.UserID)
			assert.Equal(t, tc.aud.IsGroupAudience(), got.IsGroupAudience())

			// AudienceOr 在场合存在时同样应返回它。
			assert.Equal(t, tc.aud, AudienceOr(ctx, Audience{SessionID: "fallback"}))
		})
	}
}

// TestAudienceAbsentFromContext 验证没有场合时明确报告「不存在」。
//
// 这一点很重要：调用方若把「不存在」误当成「零值场合」，就会在
// 没有场合信息的情况下按某个默认语义放行内容。
func TestAudienceAbsentFromContext(t *testing.T) {
	got, ok := AudienceFrom(context.Background())
	assert.False(t, ok, "没有放入场合时必须返回 ok=false")
	assert.Equal(t, Audience{}, got, "不存在时应返回零值场合")

	// nil context 也不应 panic。
	gotNil, okNil := AudienceFrom(nil)
	assert.False(t, okNil)
	assert.Equal(t, Audience{}, gotNil)

	// AudienceOr 在没有场合时返回 fallback。
	fallback := Audience{IsGroup: true, SessionID: "g-fallback"}
	assert.Equal(t, fallback, AudienceOr(context.Background(), fallback))
}

// TestAudienceZeroValueIsNotAPrivateConversation 钉住零值场合的语义。
//
// 零值场合没有 SessionID：它既不是某个私聊，也不是某个群。
// 因此对绑定型内容必须**不可引用**（否则等于默认放行），但仍然「可知道」
// （两轴模型的 Recall 语义），并且不能把任何内容认作「当前说话人的私事」。
func TestAudienceZeroValueIsNotAPrivateConversation(t *testing.T) {
	zero := Audience{}

	cases := []struct {
		name       string
		scope      Scope
		itemSess   string
		wantRecall bool
		wantQuo    bool
	}{
		// 公开内容：处处可知道、处处可引用。
		{"公开内容", ScopePublic, "", true, true},
		{"公开内容带会话", ScopePublic, "any", true, true},

		// 会话内容：零值场合没有会话 ID，因此不可引用。
		{"会话内容", ScopeSession, "s1", true, false},
		{"会话内容无归属", ScopeSession, "", false, false},

		// 私密内容：零值场合不是那段私聊，因此不可引用（防误泄露）。
		{"私密内容", ScopePrivate, "dm-alice", true, false},
		{"私密内容无归属", ScopePrivate, "", false, false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantRecall, Recall(tc.scope, tc.itemSess, zero),
				"Recall 期望不符：%s", tc.name)
			assert.Equal(t, tc.wantQuo, Quotable(tc.scope, tc.itemSess, zero),
				"Quotable 期望不符：%s", tc.name)

			acc := AccessOfOwned(tc.scope, tc.itemSess, "u-alice", zero)
			assert.Equal(t, tc.wantRecall, acc.Recall)
			assert.Equal(t, tc.wantQuo, acc.Quotable)
			assert.False(t, acc.Own, "零值场合没有说话人，不能把内容认作本人的私事")
		})
	}
}
