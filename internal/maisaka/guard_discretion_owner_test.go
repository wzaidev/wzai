package maisaka

// 守嘴守卫的“归属人”行为测试。
//
// 重要说明（真实契约）：当前 DiscretionGuard 的 API 只有
// Check(isGroup bool, text string)，**没有 audience / owner 参数**，
// 登记表 SecretRegistry 也只存“片段文本”，不存归属人。
// 因此本文件记录的是**代码当前的实际行为**：
//   - 群里出现任何已登记的私密片段（不论归属人是谁）都会被拦截；
//   - “归属人是当前说话人本人”这条豁免只存在于记忆注入层
//     （MemoryRecallItem.Own / visibility.AccessOfOwned），
//     发言前守卫这一层目前**没有**按归属人区分。
//
// 归属判定用 visibility.AccessOfOwned 计算（同一套判定点），
// 便于对照“注入层认为可否引用”与“守卫层实际是否拦截”。

import (
	"strings"
	"testing"

	"github.com/maibot/maibot/internal/visibility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDiscretionGuardBlocksThirdPartyPrivateFragment 验证第三方的私密片段被拦截。
//
// 场景：群聊里当前说话人是 user-a，回复里引用了 user-b 私下说过的话。
// 期望：守卫在投递前拦截，交付文本里不能出现私密片段原文。
func TestDiscretionGuardBlocksThirdPartyPrivateFragment(t *testing.T) {
	registry := visibility.NewSecretRegistry()
	var blockedReason string
	guard := NewDiscretionGuard(registry, func(reason string) { blockedReason = reason })

	// 群聊场合，当前发言人是 user-a。
	audience := visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "user-a"}

	// 这条私密内容归属 user-b（第三方）。
	secretText := "他下周就要离职了"
	access := visibility.AccessOfOwned(visibility.ScopePrivate, "dm-user-b", "user-b", audience)
	require.False(t, access.Quotable, "第三方私密内容在群里不可引用")
	require.False(t, access.Own, "这不是当前说话人自己的私事")

	require.True(t, guard.RegisterSecret(secretText), "私密片段应登记成功")

	reply := "我听说他下周就要离职了，这是真的吗"
	safe, blocked := guard.Check(true, reply)

	require.True(t, blocked, "群里引用第三方私密内容应被拦截")
	assert.Equal(t, BlockedNotice, safe, "拦截后应替换为安全兜底话术")
	assert.NotContains(t, safe, secretText, "交付文本不得包含私密片段原文")
	assert.NotContains(t, safe, "他下周就要离职了", "交付文本不得包含私密片段原文")
	assert.True(t, strings.Contains(blockedReason, "受限内容"), "应记录拦截原因，实际: %q", blockedReason)
}

// TestDiscretionGuardAllowsSpeakerOwnPrivateFragment 验证“说话人自己的私事”在守卫层的实际行为。
//
// 场景：群聊里当前说话人是 user-a，回复里引用了 user-a 自己私下说过的话。
// 按两轴模型，这属于 Own=true（本人就在场，不算泄密，只是内容本身仍不能说）。
//
// 真实行为：DiscretionGuard 目前是**无归属感知**的——它只按
// “群里 + 命中已登记片段”判定，因此 Own=true 的片段同样会被拦截。
// 本测试把这个真实契约钉住（改动行为时该测试会失败并提醒同步更新）。
func TestDiscretionGuardAllowsSpeakerOwnPrivateFragment(t *testing.T) {
	registry := visibility.NewSecretRegistry()
	guard := NewDiscretionGuard(registry, nil)

	// 群聊场合，当前发言人是 user-a。
	audience := visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "user-a"}

	// 这条私密内容归属当前说话人 user-a 本人。
	secretText := "我下周要出差三天"
	access := visibility.AccessOfOwned(visibility.ScopePrivate, "dm-user-a", "user-a", audience)
	require.True(t, access.Own, "这是当前说话人自己的私事")
	require.False(t, access.Quotable, "自己的私事在群里也不能原文复述")

	require.True(t, guard.RegisterSecret(secretText), "私密片段应登记成功")

	// 回复里**原样**包含登记片段（守卫只检测原样引用，措辞必须完全一致才能命中）。
	reply := "你之前说过：我下周要出差三天，是这样吗"
	safe, blocked := guard.Check(true, reply)

	// 真实契约：守卫无归属感知 → 自己的私事同样被拦截（替换为兜底话术）。
	assert.True(t, blocked, "当前实现的守卫不区分归属人，Own=true 的片段同样被拦截")
	assert.Equal(t, BlockedNotice, safe, "拦截后应替换为安全兜底话术")
	assert.NotContains(t, safe, secretText, "交付文本不得包含私密片段原文")
}
