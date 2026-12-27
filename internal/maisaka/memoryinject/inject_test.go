package memoryinject

// 注入块的**分区**与**有界性**测试。
//
// 两条保证：
//   - **分区**（守嘴两轴模型）：可引用的命中落在正常注入区，
//     不可引用的命中落在明确标注的受限区。受限区**保留原文**
//     （agent 必须真的知道 → 不失忆），但附带"不能复述"的禁止条款；
//     两个区互不串味（可引用的绝不出现在受限区，反之亦然）。
//   - **有界**：命中条数与总长度都有上限；超限时被丢弃的是
//     **最低分的**那些（不是随机的），且最终长度不超过上限。

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// injectSplitSections 把注入块按分区标记切成两段。
//
// 返回 (正常注入区, 受限区)。
func injectSplitSections(block string) (quotable, restricted string) {
	idx := strings.Index(block, RestrictedSectionHeader)
	if idx < 0 {
		return block, ""
	}
	return block[:idx], block[idx:]
}

// TestInjectedBlockSeparatesQuotableAndRestricted 验证注入块严格分区。
func TestInjectedBlockSeparatesQuotableAndRestricted(t *testing.T) {
	const (
		publicContent  = "公开内容：每周三有技术分享"
		sessionContent = "别人的会话内容：项目代号是蓝鲸"
		privateContent = "第三方私事：他要下个月离职"
	)

	hits := []MemoryHit{
		{Content: publicContent, Quotable: true, Score: 0.9},
		{Content: sessionContent, Quotable: false, Score: 0.8},
		{Content: privateContent, Quotable: false, Score: 0.7},
	}

	block := FormatPartitionedReference(hits, 0, 0)
	require.NotEmpty(t, block, "注入块不应为空")

	quotable, restricted := injectSplitSections(block)
	require.NotEmpty(t, restricted, "应存在受限区")

	// 可引用内容在正常注入区。
	assert.Contains(t, quotable, publicContent, "可引用内容应落在正常注入区")

	// 不可引用内容**绝不能**出现在正常注入区。
	assert.NotContains(t, quotable, sessionContent, "不可引用的会话内容不得混进正常注入区")
	assert.NotContains(t, quotable, privateContent, "第三方私事不得混进正常注入区")

	// 不可引用内容落在受限区（不失忆：agent 得真的知道）。
	assert.Contains(t, restricted, sessionContent, "不可引用的会话内容应落在受限区")
	assert.Contains(t, restricted, privateContent, "第三方私事应落在受限区")

	// 受限区必须带禁止条款。
	assert.Contains(t, restricted, "绝不能复述具体内容", "受限区必须禁止复述原文")
	assert.Contains(t, restricted, "不要说“我不知道”", "受限区必须禁止矢口否认")
	assert.Contains(t, restricted, "泄密线索", "受限区必须禁止暗示私聊来源")

	// 正常注入区也不能出现受限区的禁止条款（条款只属于受限区）。
	assert.NotContains(t, quotable, RestrictedSectionHeader, "正常区不应带受限区标题")
	assert.NotContains(t, quotable, "绝不能复述具体内容", "正常区不应带受限区的禁止条款")

	// 只有受限内容时：也应成块，且全部落在受限区。
	onlyRestricted := FormatPartitionedReference([]MemoryHit{
		{Content: privateContent, Quotable: false},
	}, 0, 0)
	require.NotEmpty(t, onlyRestricted)
	quotable2, restricted2 := injectSplitSections(onlyRestricted)
	assert.NotContains(t, quotable2, privateContent, "只有受限内容时正常区不应有内容")
	assert.Contains(t, restricted2, privateContent, "只有受限内容时也应进受限区")
}

// TestInjectedBlockIsBounded 验证注入块有界，且丢弃的是最低分的命中。
//
// 两个上限：
//   - **条数上限**：命中按相关度从高到低传入，超限时保留前 N 条；
//   - **长度上限**：总字符数不超过 maxChars（截断标记也计入上限内）。
//
// 关键断言：被丢弃的必须是**最低分**的那几条，不能是随机的。
func TestInjectedBlockIsBounded(t *testing.T) {
	t.Run("条数上限保留最高分的命中", func(t *testing.T) {
		const maxHits = 3
		const total = 10

		// 相关度从高到低构造（分数越高越靠前）。
		hits := make([]MemoryHit, 0, total)
		for i := 0; i < total; i++ {
			hits = append(hits, MemoryHit{
				Content:  fmt.Sprintf("命中-%02d", i),
				Quotable: true,
				Score:    float64(total-i) / float64(total),
			})
		}

		block := FormatPartitionedReference(hits, maxHits, 0)
		require.NotEmpty(t, block)

		// 最高分的 maxHits 条必须都在。
		for i := 0; i < maxHits; i++ {
			assert.Contains(t, block, fmt.Sprintf("命中-%02d", i),
				"第 %d 名（最高分）应被保留", i)
		}
		// 其余（最低分的）必须被丢弃。
		for i := maxHits; i < total; i++ {
			assert.NotContains(t, block, fmt.Sprintf("命中-%02d", i),
				"第 %d 名（最低分）应被丢弃", i)
		}
	})

	t.Run("长度上限不被突破", func(t *testing.T) {
		const maxChars = 300
		// 造一堆很长的命中，确保一定超限。
		long := strings.Repeat("很长的一段记忆内容", 50)
		hits := make([]MemoryHit, 0, 40)
		for i := 0; i < 40; i++ {
			hits = append(hits, MemoryHit{
				Content:  fmt.Sprintf("%02d-%s", i, long),
				Quotable: true,
				Score:    float64(40-i) / 40,
			})
		}

		block := FormatPartitionedReference(hits, 0, maxChars)
		require.NotEmpty(t, block)
		assert.LessOrEqual(t, len([]rune(block)), maxChars,
			"注入块长度必须不超过上限 %d，实际 %d", maxChars, len([]rune(block)))
	})

	t.Run("长度上限对旧路径同样生效", func(t *testing.T) {
		// FormatReference 是旧路径（无可引用标记），也必须守住上限。
		const maxChars = 200
		long := strings.Repeat("记忆内容", 100)
		hits := []string{long, long, long}

		block := FormatReference(hits, maxChars)
		require.NotEmpty(t, block)
		assert.LessOrEqual(t, len([]rune(block)), maxChars,
			"旧路径的注入块长度必须不超过上限 %d，实际 %d", maxChars, len([]rune(block)))
	})

	t.Run("未超限时不截断", func(t *testing.T) {
		block := FormatPartitionedReference([]MemoryHit{
			{Content: "很短的内容", Quotable: true},
		}, 0, 1000)
		assert.NotContains(t, block, "...", "未超限不应出现截断标记")
	})
}
