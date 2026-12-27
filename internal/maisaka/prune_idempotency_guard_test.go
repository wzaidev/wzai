package maisaka

// prune 幂等性的回归测试（compaction_tokens.go PruneHistory）。
//
// 不变量：prune 是**不动点** —— 对同一段历史剪枝一次之后再剪一次，
// 第二次不应该再改变任何内容。
//
// 这条不变量很重要：prune 每轮对话都会跑，如果它不是幂等的，
// 就会一轮比一轮剪得更多，历史会被慢慢啃空（而且这种退化很难被发现）。
//
// 构造复用同包已有的 wiringUserMsg（compaction_wiring_test.go）。

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

// guardToolResult 造一条工具结果消息。
func guardToolResult(id, content string) maisakaCtx.Message {
	return &maisakaCtx.ToolResultMessage{
		Content:    content,
		TS:         time.Unix(int64(len(id)), 0),
		ToolCallID: id,
		ToolName:   "search",
		Success:    true,
	}
}

// guardPruneTexts 抽取每条消息的可读文本，用于比较两次剪枝的差异。
func guardPruneTexts(msgs []maisakaCtx.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if m == nil {
			out = append(out, "<nil>")
			continue
		}
		out = append(out, m.ProcessedPlainText())
	}
	return out
}

// TestPruneHistoryIsIdempotent 验证剪枝是幂等的。
func TestPruneHistoryIsIdempotent(t *testing.T) {
	long := strings.Repeat("工具返回了很长的一段内容。", 200)

	history := []maisakaCtx.Message{
		wiringUserMsg(0),
		guardToolResult("t1", long),
		guardToolResult("t2", long),        // 与 t1 完全相同 → 触发去重
		guardToolResult("t3", long+"其它内容"), // 触发压缩
		wiringUserMsg(1),
		wiringUserMsg(2),
	}

	opts := DefaultPruneOptions()
	opts.ProtectTailCount = 2

	first := PruneHistory(history, opts)
	require.NotEmpty(t, first.Messages)

	second := PruneHistory(first.Messages, opts)
	assert.Equal(t, guardPruneTexts(first.Messages), guardPruneTexts(second.Messages),
		"第二次剪枝不应再改变任何内容（prune 必须是幂等的）")
}

// TestPruneHistoryRepeatedThreeTimes 验证反复剪枝仍然稳定。
func TestPruneHistoryRepeatedThreeTimes(t *testing.T) {
	long := strings.Repeat("重复内容。", 300)
	history := []maisakaCtx.Message{
		wiringUserMsg(0),
		guardToolResult("a", long),
		guardToolResult("b", long),
		wiringUserMsg(1),
	}
	opts := DefaultPruneOptions()
	opts.ProtectTailCount = 1

	first := PruneHistory(history, opts)
	second := PruneHistory(first.Messages, opts)
	third := PruneHistory(second.Messages, opts)

	assert.Equal(t, guardPruneTexts(second.Messages), guardPruneTexts(third.Messages),
		"第三次剪枝不应再改变内容")
}

// TestPruneHistoryKeepsTailProtected 验证尾部保护区不被裁剪。
func TestPruneHistoryKeepsTailProtected(t *testing.T) {
	long := strings.Repeat("工具内容。", 300)
	tailText := "最近的一条用户消息"
	history := []maisakaCtx.Message{
		wiringUserMsg(0),
		guardToolResult("t1", long),
		wiringUserMsg(1),
		&maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{VisibleText: tailText, TS: time.Unix(9, 0)},
			Original:       &maisakaCtx.SessionMessageRef{MessageID: "tail"},
		},
	}
	opts := DefaultPruneOptions()
	opts.ProtectTailCount = 1

	res := PruneHistory(history, opts)
	texts := guardPruneTexts(res.Messages)
	require.NotEmpty(t, texts)
	assert.Equal(t, tailText, texts[len(texts)-1], "尾部受保护的消息必须原样保留")
}

// TestPruneHistoryEmpty 验证空历史不会 panic。
func TestPruneHistoryEmpty(t *testing.T) {
	assert.NotPanics(t, func() {
		res := PruneHistory(nil, DefaultPruneOptions())
		assert.Empty(t, res.Messages)
	})
}
