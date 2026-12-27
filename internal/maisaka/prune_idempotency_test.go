package maisaka

// 确定性 prune 的**幂等性**与尾部保护测试。
//
// 契约：
//   - prune 跑两遍的结果必须与跑一遍相同（幂等）——否则每轮对话都会
//     把工具结果再压一层（摘要套摘要，逐轮劣化）；
//   - 尾部保护区（默认 20 条）内的消息**不得**被裁剪；
//   - 历史比保护区还短时，全部内容都受保护，一条都不能裁。

import (
	"strings"
	"testing"
	"time"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pruneMarkerToolMsg 构造带唯一标记的工具结果消息。
//
// 标记用于精确断言“哪条消息被改了、哪条原样保留”。
func pruneMarkerToolMsg(marker, content string) maisakaCtx.Message {
	return &maisakaCtx.ToolResultMessage{
		Content:    marker + "::" + content,
		TS:         time.Unix(1, 0),
		ToolName:   "read_file",
		ToolCallID: "c-" + marker,
		Success:    true,
	}
}

// pruneContentOf 取工具结果消息的正文。
func pruneContentOf(t *testing.T, msg maisakaCtx.Message) string {
	t.Helper()
	tr, ok := msg.(*maisakaCtx.ToolResultMessage)
	require.True(t, ok, "应为工具结果消息，实际 %T", msg)
	return tr.Content
}

// TestPruneHistoryIdempotentAcrossPasses 验证 prune 跑两遍等于跑一遍。
//
// 构造一份同时包含以下内容的历史：
//   - 完全相同的工具结果（去重 pass）；
//   - 超长的旧工具结果（压缩 pass）；
//   - 带图片的工具结果（图片退休 pass）。
//
// 断言：第一次 prune 的结果再 prune 一次，内容完全不变（且第二次
// 不再回收任何 token、不再裁剪任何条数）。
//
// 与 prune_idempotency_guard_test.go 的分工：那边验证"内容不变"，
// 这里额外断言**计数**也不变（PrunedCount/DeduplicatedCount/ReclaimedTokens
// 第二次必须全为 0），并且覆盖图片退休 pass。
func TestPruneHistoryIdempotentAcrossPasses(t *testing.T) {
	opts := PruneOptions{ProtectTailCount: 5, MinPruneChars: 200, KeepToolImages: 2}

	longContent := strings.Repeat("L", 3000)
	duplicate := strings.Repeat("D", 3000)

	history := []maisakaCtx.Message{
		pruneMarkerToolMsg("m01", duplicate),   // 与 m02 完全相同
		pruneMarkerToolMsg("m02", duplicate),   // 与 m01 完全相同
		pruneMarkerToolMsg("m03", longContent), // 超长旧结果
		pruneMarkerToolMsg("m04", "[image] payload-04"),
		pruneMarkerToolMsg("m05", "[image] payload-05"),
		pruneMarkerToolMsg("m06", "[image] payload-06"), // 尾部保护区起点之后
		pruneMarkerToolMsg("m07", "尾部受保护的内容"),
	}

	// 第一次 prune。
	first := PruneHistory(history, opts)
	require.Equal(t, len(history), len(first.Messages), "prune 不改变消息条数")
	require.Positive(t, first.PrunedCount, "第一次应有裁剪发生")

	// 第二次 prune（输入是第一次的输出）。
	second := PruneHistory(first.Messages, opts)

	require.Equal(t, len(first.Messages), len(second.Messages), "第二次 prune 不改变条数")
	assert.Equal(t, 0, second.PrunedCount, "第二次 prune 不应再裁剪任何内容")
	assert.Equal(t, 0, second.DeduplicatedCount, "第二次 prune 不应再去重")
	assert.Equal(t, 0, second.ReclaimedTokens, "第二次 prune 不应再回收 token")

	// 逐条比对内容完全一致。
	for i := range first.Messages {
		assert.Equal(t,
			pruneContentOf(t, first.Messages[i]),
			pruneContentOf(t, second.Messages[i]),
			"第 %d 条在第二次 prune 后发生了变化", i)
	}

	// 第三次同样不变（幂等不是“只成立一次”）。
	third := PruneHistory(second.Messages, opts)
	assert.Equal(t, 0, third.PrunedCount, "第三次 prune 也不应再裁剪")
	for i := range second.Messages {
		assert.Equal(t,
			pruneContentOf(t, second.Messages[i]),
			pruneContentOf(t, third.Messages[i]),
			"第 %d 条在第三次 prune 后发生了变化", i)
	}
}

// TestPruneHistoryTailProtectionBoundary 验证尾部保护区被尊重。
//
// 两个场景：
//  1. 历史长于保护区：保护区内的消息一条都不能被裁剪；
//  2. 历史**短于**保护区（5 条 vs 保护 20 条）：全部受保护，一条都不能裁。
//
// 与 prune_idempotency_guard_test.go 的分工：那边只验证"最后一条"原样保留，
// 这里用唯一标记逐条精确断言，并覆盖"历史比保护区还短"的场景。
func TestPruneHistoryTailProtectionBoundary(t *testing.T) {
	t.Run("保护区内的消息原样保留", func(t *testing.T) {
		const protectTail = 3
		opts := PruneOptions{ProtectTailCount: protectTail, MinPruneChars: 200, KeepToolImages: 1}

		longContent := strings.Repeat("L", 3000)
		history := []maisakaCtx.Message{
			pruneMarkerToolMsg("old-1", longContent),  // 保护区外 → 应被压缩
			pruneMarkerToolMsg("old-2", longContent),  // 保护区外 → 应被压缩
			pruneMarkerToolMsg("tail-1", longContent), // 保护区内 → 原样
			pruneMarkerToolMsg("tail-2", longContent), // 保护区内 → 原样
			pruneMarkerToolMsg("tail-3", longContent), // 保护区内 → 原样
		}

		res := PruneHistory(history, opts)

		// 保护区外的被压缩（长度明显变短）。
		for _, i := range []int{0, 1} {
			content := pruneContentOf(t, res.Messages[i])
			assert.Less(t, len([]rune(content)), len([]rune(longContent)),
				"第 %d 条在保护区外，应被压缩", i)
			assert.Contains(t, content, "输出摘要", "第 %d 条应被压成摘要", i)
		}

		// 保护区内的原样保留（含标记前缀，逐条精确比对）。
		for _, i := range []int{2, 3, 4} {
			content := pruneContentOf(t, res.Messages[i])
			marker := "tail-" + testItoa(i-1)
			assert.Equal(t, marker+"::"+longContent, content,
				"第 %d 条在保护区内，必须原样保留", i)
		}
	})

	t.Run("历史短于保护区时一条都不裁", func(t *testing.T) {
		opts := PruneOptions{ProtectTailCount: 20, MinPruneChars: 200, KeepToolImages: 1}

		longContent := strings.Repeat("L", 3000)
		history := []maisakaCtx.Message{
			pruneMarkerToolMsg("s1", longContent),
			pruneMarkerToolMsg("s2", longContent),
			pruneMarkerToolMsg("s3", longContent),
			pruneMarkerToolMsg("s4", longContent),
			pruneMarkerToolMsg("s5", longContent),
		}

		res := PruneHistory(history, opts)

		assert.Equal(t, 0, res.PrunedCount, "历史短于保护区时不应裁剪任何内容")
		assert.Equal(t, 0, res.DeduplicatedCount, "历史短于保护区时不应去重")
		assert.Equal(t, 0, res.ReclaimedTokens, "历史短于保护区时不应回收 token")

		// 逐条原样保留（标记都还在）。
		for i, msg := range res.Messages {
			content := pruneContentOf(t, msg)
			assert.Contains(t, content, "s"+testItoa(i+1), "第 %d 条必须原样保留", i)
			assert.NotContains(t, content, "输出摘要", "第 %d 条不应被压缩", i)
			assert.NotContains(t, content, "工具结果相同", "第 %d 条不应被去重", i)
		}
	})

	t.Run("短历史中去重也不得破坏尾部保护", func(t *testing.T) {
		// 历史只有 3 条（全部在保护区内），但其中两条内容相同。
		// 去重是 pass 1（无损、且不区分保护区）——它只把旧份换成引用，
		// 最新一份仍保留完整内容，因此**不算**裁剪保护区。
		opts := PruneOptions{ProtectTailCount: 20, MinPruneChars: 200, KeepToolImages: 1}
		same := strings.Repeat("S", 3000)
		history := []maisakaCtx.Message{
			pruneMarkerToolMsg("d1", same),
			pruneMarkerToolMsg("d2", same),
			pruneMarkerToolMsg("d3", same),
		}

		res := PruneHistory(history, opts)

		// 最新一份必须保持完整内容（无损去重）。
		assert.Contains(t, pruneContentOf(t, res.Messages[2]), same, "最新一份应保持完整")
		// 没有被压成摘要（压缩 pass 受尾部保护）。
		assert.NotContains(t, pruneContentOf(t, res.Messages[2]), "输出摘要", "不应被压缩")
	})
}
