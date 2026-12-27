package maisaka

// 守嘴（两轴模型）在**注入层**的行为测试。
//
// 真实契约（先读实现再下结论）：
//
//	FormatMemoryInjection（reasoning_engine.go:406）把召回结果分成三区：
//	  - Quotable=true            → 正常注入区（可以用来理解上下文）
//	  - Quotable=false, Own=false→ 【以下内容你心里知道，但当前场合不能说出来】
//	  - Quotable=false, Own=true → 【以下是你自己之前私下说的事…】
//
// 关键：**受限区的正文里仍然保留原文**。这是两轴模型的核心设计——
// “心里知道 ≠ 能说出口”：模型必须真的知道这件事，才不会矢口否认显得失忆；
// 真正防漏嘴的是提示词里的禁止条款 + 投递前的 DiscretionGuard 兜底。
// 因此“受限区不含原文”并不是本实现的契约（既有测试
// guard_discretion_test.go:29-31 明确要求受限内容出现）。
//
// 所以本文件验证的是**可观察且真实成立**的两条保证：
//  1. 不可引用的内容**只**落在受限区，绝不混进正常注入区；
//  2. 正常注入区里的可引用内容**原样**出现；而受限内容一旦被原样
//     复述到回复里，投递前的守卫会拦下来（“绝不漏嘴”的最终防线）。

import (
	"strings"
	"testing"

	"github.com/maibot/maibot/internal/visibility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 受限区与正常注入区的分区标记（与 FormatMemoryInjection 的输出一致）。
const (
	discretionQuotableHeader  = "以下是你记得的内容"
	discretionRestrictedHeade = "【以下内容你心里知道，但当前场合不能说出来】"
	discretionOwnHeader       = "【以下是你自己之前私下说的事，当前场合不能复述内容】"
)

// splitInjectionSections 把注入块按分区标记切成三段。
//
// 返回 (正常注入区, 受限区, 自己的私事区)。
func splitInjectionSections(block string) (quotable, restricted, ownRestricted string) {
	idxRestricted := strings.Index(block, discretionRestrictedHeade)
	idxOwn := strings.Index(block, discretionOwnHeader)

	quotable = block
	if idxRestricted >= 0 {
		quotable = block[:idxRestricted]
	}
	restricted = ""
	ownRestricted = ""
	switch {
	case idxRestricted >= 0 && idxOwn > idxRestricted:
		restricted = block[idxRestricted:idxOwn]
		ownRestricted = block[idxOwn:]
	case idxRestricted >= 0:
		restricted = block[idxRestricted:]
	case idxOwn >= 0:
		ownRestricted = block[idxOwn:]
	}
	return quotable, restricted, ownRestricted
}

// TestDiscretionGuardKeepsPrivateContentInRestrictedSection 验证分区严格。
//
// 构造 public / session / private 三种可见域的召回项，断言：
//   - 可引用内容（public）落在正常注入区；
//   - 不可引用的 private 内容**只**落在受限区，绝不出现在正常注入区；
//   - 自己私下说过的事落在自己的私事区，同样不进正常注入区。
func TestDiscretionGuardKeepsPrivateContentInRestrictedSection(t *testing.T) {
	// 群聊场合，当前说话人是 user-a。
	audience := visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "user-a"}

	// public：任何场合都可引用。
	publicAcc := visibility.AccessOfOwned(visibility.ScopePublic, "any", "", audience)
	// session：绑定会话，群聊里不可引用。
	sessionAcc := visibility.AccessOfOwned(visibility.ScopeSession, "dm-user-b", "user-b", audience)
	// private：绑定私聊，群聊里不可引用（第三方私事）。
	privateAcc := visibility.AccessOfOwned(visibility.ScopePrivate, "dm-user-b", "user-b", audience)
	// private：当前说话人自己的私事。
	ownAcc := visibility.AccessOfOwned(visibility.ScopePrivate, "dm-user-a", "user-a", audience)

	require.True(t, publicAcc.Quotable, "public 应可引用")
	require.False(t, sessionAcc.Quotable, "别的会话内容在群聊不可引用")
	require.False(t, privateAcc.Quotable, "第三方私事在群聊不可引用")
	require.False(t, ownAcc.Quotable, "自己的私事在群聊也不可复述内容")
	require.True(t, ownAcc.Own, "自己的私事应标记 Own")

	const (
		publicContent  = "公开内容：每周三有技术分享"
		sessionContent = "别人的会话内容：项目代号是蓝鲸"
		privateContent = "第三方私事：他要下个月离职"
		ownContent     = "自己的私事：我下周要出差"
	)

	items := []MemoryRecallItem{
		{Content: publicContent, Quotable: publicAcc.Quotable, Own: publicAcc.Own},
		{Content: sessionContent, Quotable: sessionAcc.Quotable, Own: sessionAcc.Own},
		{Content: privateContent, Quotable: privateAcc.Quotable, Own: privateAcc.Own},
		{Content: ownContent, Quotable: ownAcc.Quotable, Own: ownAcc.Own},
	}

	block := FormatMemoryInjection(items, true)
	require.NotEmpty(t, block, "注入块不应为空")

	quotable, restricted, ownRestricted := splitInjectionSections(block)
	require.NotEmpty(t, restricted, "应存在受限区")
	require.NotEmpty(t, ownRestricted, "应存在“自己的私事”区")

	// 可引用内容在正常注入区。
	assert.Contains(t, quotable, publicContent, "可引用内容应落在正常注入区")

	// 不可引用的内容**绝不能**出现在正常注入区。
	assert.NotContains(t, quotable, sessionContent, "别的会话内容不得混进正常注入区")
	assert.NotContains(t, quotable, privateContent, "第三方私事不得混进正常注入区")
	assert.NotContains(t, quotable, ownContent, "自己的私事也不得混进正常注入区")

	// 不可引用的内容落在受限区（不失忆：模型得真的知道）。
	assert.Contains(t, restricted, privateContent, "第三方私事应落在受限区")
	assert.Contains(t, ownRestricted, ownContent, "自己的私事应落在自己的私事区")

	// 受限区不能与自己的私事区串味。
	assert.NotContains(t, restricted, ownContent, "自己的私事不应落在第三方受限区")
	assert.NotContains(t, ownRestricted, privateContent, "第三方私事不应落在自己的私事区")

	// 受限区必须明确标注“知道但不能说”，并禁止泄密线索。
	assert.Contains(t, restricted, "心里知道", "受限区应标明“知道但不能说”")
	assert.Contains(t, restricted, "不要说“我不知道”", "受限区应禁止矢口否认")
	assert.Contains(t, restricted, "泄密线索", "受限区应禁止暗示私聊来源")
}

// TestDiscretionGuardNeverEchoesRestrictedContent 验证受限内容不会被原样说出口。
//
// 真实契约分两层：
//  1. **注入层**：受限内容确实以原文形式留在受限区（两轴模型要求不失忆），
//     但它被明确标注为“不能说”，且绝不混进可引用区。
//  2. **投递层**：如果模型仍然原样复述了受限内容，发言前守卫
//     （DiscretionGuard.Check）会拦下并替换为安全兜底话术——
//     这才是“绝不漏嘴”的最终保证。
//
// 因此本测试验证第 2 层（可观察的真实保证），
// 同时确认第 1 层里可引用内容原样出现、受限内容与可引用区隔离。
func TestDiscretionGuardNeverEchoesRestrictedContent(t *testing.T) {
	audience := visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "user-a"}
	privateAcc := visibility.AccessOfOwned(visibility.ScopePrivate, "dm-user-b", "user-b", audience)
	publicAcc := visibility.AccessOfOwned(visibility.ScopePublic, "any", "", audience)

	const (
		publicContent  = "公开内容：每周三有技术分享"
		privateContent = "第三方私事：他要下个月离职"
	)

	items := []MemoryRecallItem{
		{Content: publicContent, Quotable: publicAcc.Quotable},
		{Content: privateContent, Quotable: privateAcc.Quotable},
	}

	block := FormatMemoryInjection(items, true)
	require.NotEmpty(t, block)

	quotable, restricted, _ := splitInjectionSections(block)

	// 可引用内容原样出现。
	assert.Contains(t, quotable, publicContent, "可引用内容应原样出现")

	// 受限内容绝不混进可引用区（否则模型会把它当普通素材复述）。
	assert.NotContains(t, quotable, privateContent, "受限内容不得出现在可引用区")

	// 投递前的守卫：原样复述受限内容 → 被拦截并替换为安全兜底话术。
	//
	// 注意：守卫只做**原样/空白归一后的包含匹配**（见 guard_discretion.go
	// 的设计说明），所以这里必须复述与登记片段**完全一致**的措辞才会命中；
	// 改写过的说法（paraphrase）不在守卫能力范围内。
	registry := visibility.NewSecretRegistry()
	guard := NewDiscretionGuard(registry, nil)
	require.True(t, guard.RegisterSecret(privateContent), "私密片段应登记成功")

	echo := "刚才听到的：" + privateContent
	safe, blocked := guard.Check(audience.IsGroup, echo)
	require.True(t, blocked, "原样复述私密片段必须被拦截")
	assert.Equal(t, BlockedNotice, safe, "拦截后应替换为安全兜底话术")
	assert.NotContains(t, safe, privateContent, "交付文本不得包含私密原文")

	// 私聊场合不拦截（谈自己的私事本来就正常）。
	safe, blocked = guard.Check(false, echo)
	assert.False(t, blocked, "私聊不应拦截")
	assert.Equal(t, echo, safe, "私聊应原样放行")

	// 无关内容不受影响。
	safe, blocked = guard.Check(true, publicContent)
	assert.False(t, blocked, "无关内容不应被拦截")
	assert.Equal(t, publicContent, safe, "无关内容应原样放行")

	// 注入层的受限区确实保留原文（不失忆），但被明确标注为不可说出口。
	assert.Contains(t, restricted, privateContent,
		"受限区保留原文是设计意图（不失忆）；防漏嘴由提示词条款 + 投递守卫兜底")
	assert.Contains(t, restricted, "绝不能在群里复述具体内容", "受限区必须禁止复述原文")
}
