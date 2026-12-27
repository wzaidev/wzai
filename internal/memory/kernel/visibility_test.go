package kernel

// 守嘴机制在记忆内核层的单元测试（两轴模型：知道 ≠ 能说）。
//
// 语义：
//   - private 记忆在群里**仍然会被召回**（agent 心里要知道，不失忆）；
//   - 但 Quotable=false —— 回复里不能复述原文；
//   - 公开记忆处处可引用。
//
// 注意：内核的 FTS/BM25 分词器对中文按单字切分，中文查询的召回不稳定。
// 这里用 ASCII 关键词，保证测试测的是“可见性/可引用性”而不是分词行为。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/visibility"
)

// ingestScoped 写入一条带可见域的记忆。
func ingestScoped(t *testing.T, k *Kernel, sessionID, content string, scope visibility.Scope) {
	t.Helper()
	err := k.Ingest(context.Background(), []contracts.MemoryRecord{{
		SessionID: sessionID,
		Platform:  "test",
		UserID:    "user1",
		Content:   content,
		Role:      "turn",
		Timestamp: time.Now(),
		Metadata: map[string]any{
			"visibility_scope": string(scope),
		},
	}})
	require.NoError(t, err)
}

// searchWithAudience 按当前场合检索。
func searchWithAudience(t *testing.T, k *Kernel, query string, aud visibility.Audience) []contracts.MemoryHit {
	t.Helper()
	opts := map[string]any{AudienceOptKey: aud}
	hits, err := k.Search(context.Background(), query, 10, opts)
	require.NoError(t, err)
	return hits
}

// hitByContent 找到指定内容的命中。
func hitByContent(hits []contracts.MemoryHit, want string) (contracts.MemoryHit, bool) {
	for _, h := range hits {
		if h.Content == want {
			return h, true
		}
	}
	return contracts.MemoryHit{}, false
}

// TestKernelPrivateKnownButNotQuotableInGroup 验证核心语义：群里知道但不能说。
func TestKernelPrivateKnownButNotQuotableInGroup(t *testing.T) {
	k := newTestKernel(t)
	ingestScoped(t, k, "dm-alice", "secret resignation plan next week", visibility.ScopePrivate)

	groupAud := visibility.Audience{IsGroup: true, SessionID: "group-1"}
	hits := searchWithAudience(t, k, "resignation", groupAud)
	hit, ok := hitByContent(hits, "secret resignation plan next week")
	require.True(t, ok, "群聊应能召回私聊记忆（不失忆）")
	assert.False(t, hit.Quotable, "群聊里私聊记忆不可引用")
	assert.Equal(t, string(visibility.ScopePrivate), hit.Scope)
}

// TestKernelPrivateQuotableInOwnDM 验证私聊能引用自己的私密记忆。
func TestKernelPrivateQuotableInOwnDM(t *testing.T) {
	k := newTestKernel(t)
	ingestScoped(t, k, "dm-alice", "secret resignation plan next week", visibility.ScopePrivate)

	dmAud := visibility.Audience{IsGroup: false, SessionID: "dm-alice"}
	hits := searchWithAudience(t, k, "resignation", dmAud)
	hit, ok := hitByContent(hits, "secret resignation plan next week")
	require.True(t, ok)
	assert.True(t, hit.Quotable, "私聊里应可引用")
}

// TestKernelSessionNotQuotableInOtherGroup 验证跨群不可引用。
func TestKernelSessionNotQuotableInOtherGroup(t *testing.T) {
	k := newTestKernel(t)
	ingestScoped(t, k, "group-1", "exclusive layoff discussion details", visibility.ScopeSession)

	group2Aud := visibility.Audience{IsGroup: true, SessionID: "group-2"}
	hits := searchWithAudience(t, k, "layoff", group2Aud)
	hit, ok := hitByContent(hits, "exclusive layoff discussion details")
	require.True(t, ok, "别的群也应知道这件事存在")
	assert.False(t, hit.Quotable, "别的群不可引用本群记忆")
}

// TestKernelSessionQuotableInOwnGroup 验证本群可引用。
func TestKernelSessionQuotableInOwnGroup(t *testing.T) {
	k := newTestKernel(t)
	ingestScoped(t, k, "group-1", "public resignation topic in group", visibility.ScopeSession)

	groupAud := visibility.Audience{IsGroup: true, SessionID: "group-1"}
	hits := searchWithAudience(t, k, "topic", groupAud)
	hit, ok := hitByContent(hits, "public resignation topic in group")
	require.True(t, ok)
	assert.True(t, hit.Quotable, "本群应可引用本群记忆")
}

// TestKernelPublicAlwaysQuotable 验证公开记忆处处可引用。
func TestKernelPublicAlwaysQuotable(t *testing.T) {
	k := newTestKernel(t)
	ingestScoped(t, k, "", "robot likes cats public setting", visibility.ScopePublic)

	for _, aud := range []visibility.Audience{
		{IsGroup: true, SessionID: "group-1"},
		{IsGroup: false, SessionID: "dm-alice"},
	} {
		hits := searchWithAudience(t, k, "cats", aud)
		hit, ok := hitByContent(hits, "robot likes cats public setting")
		require.True(t, ok, "公开记忆应处处可召回")
		assert.True(t, hit.Quotable, "公开记忆应处处可引用")
	}
}

// TestKernelAudienceViaContext 验证可从 context 取场合（召回链路兜底）。
func TestKernelAudienceViaContext(t *testing.T) {
	k := newTestKernel(t)
	ingestScoped(t, k, "dm-alice", "secret resignation plan next week", visibility.ScopePrivate)

	ctx := visibility.WithAudience(context.Background(),
		visibility.Audience{IsGroup: true, SessionID: "group-1"})
	hits, err := k.Search(ctx, "resignation", 10, nil)
	require.NoError(t, err)
	hit, ok := hitByContent(hits, "secret resignation plan next week")
	require.True(t, ok)
	assert.False(t, hit.Quotable, "群聊场合不可引用私聊记忆")
}

// TestKernelNoAudienceFilterDisables 验证管理端可显式关闭可见域处理。
func TestKernelNoAudienceFilterDisables(t *testing.T) {
	k := newTestKernel(t)
	ingestScoped(t, k, "dm-alice", "secret resignation plan next week", visibility.ScopePrivate)

	hits, err := k.Search(context.Background(), "resignation", 10,
		map[string]any{NoAudienceOptKey: true})
	require.NoError(t, err)
	hit, ok := hitByContent(hits, "secret resignation plan next week")
	require.True(t, ok)
	assert.True(t, hit.Quotable, "显式关闭过滤后应可引用")
}
