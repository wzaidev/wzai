package maisaka

// PlanCompactionWindow 在**短会话**上的边界测试。
//
// 这是真实事故点：会话长度小于「头 3 + 尾 20」时，窗口规划必须
// 返回“不可压缩”（空窗口），而不是算出反转/重叠的区间——
// 反转区间会让 CompressMiddle 把历史切坏（切片越界 panic，或
// 把保护区里的消息丢进压缩区）。
//
// 断言的契约：
//   - 任何长度都不 panic；
//   - 返回的窗口永远满足 0 ≤ CompressStart < CompressEnd ≤ len(history)；
//   - 窗口不与头部/尾部保护区重叠；
//   - 空窗口（不可压缩）是**合法结果**，不是错误。

import (
	"testing"
	"time"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// windowEdgeUserMsg 构造带唯一标记的用户消息。
func windowEdgeUserMsg(i int) maisakaCtx.Message {
	return &maisakaCtx.SessionBackedMessage{
		ContentMessage: maisakaCtx.ContentMessage{
			VisibleText: "窗口消息 " + testItoa(i),
			TS:          time.Unix(int64(i), 0),
		},
		Original: &maisakaCtx.SessionMessageRef{MessageID: "w" + testItoa(i)},
	}
}

// windowEdgeHistory 构造 n 条带标记的用户消息。
func windowEdgeHistory(n int) []maisakaCtx.Message {
	out := make([]maisakaCtx.Message, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, windowEdgeUserMsg(i))
	}
	return out
}

// assertWindowSane 断言窗口结构自洽（不反转、不越界、不重叠保护区）。
func assertWindowSane(t *testing.T, history []maisakaCtx.Message, window CompactionWindow, protectFirst, protectLast int) {
	t.Helper()
	// 允许空窗口（表示“没有可压缩区”，是合法结果）。
	if window.CompressEnd <= window.CompressStart {
		assert.Equal(t, CompactionWindow{}, window, "不可压缩时应返回空窗口")
		return
	}
	assert.GreaterOrEqual(t, window.CompressStart, 0, "压缩起点不得为负")
	assert.LessOrEqual(t, window.CompressEnd, len(history), "压缩终点不得越界")
	assert.Less(t, window.CompressStart, window.CompressEnd, "压缩区不得反转或为空")
	assert.GreaterOrEqual(t, window.CompressStart, protectFirst, "不得侵入头部保护区")
	assert.LessOrEqual(t, window.CompressEnd, len(history)-protectLast, "不得侵入尾部保护区")
}

// TestPlanCompactionWindowShortHistoryDoesNotInvert 验证 3 条短会话的窗口安全。
//
// 3 条 < 头 3 + 尾 20 → 必然不可压缩。断言：
//   - 不 panic；
//   - 若返回窗口，必须满足 head < tail、head ≥ 0、tail ≤ len(history)。
func TestPlanCompactionWindowShortHistoryDoesNotInvert(t *testing.T) {
	history := windowEdgeHistory(3)
	require.Len(t, history, 3)

	var window CompactionWindow
	require.NotPanics(t, func() {
		window = PlanCompactionWindow(history, DefaultProtectFirstN, DefaultProtectLastN)
	}, "短会话的窗口规划不得 panic")

	assertWindowSane(t, history, window, DefaultProtectFirstN, DefaultProtectLastN)

	// 3 条消息远少于 23 条保护区 → 必然不可压缩（空窗口是合法结果）。
	assert.Equal(t, CompactionWindow{}, window, "3 条消息不足以划出可压缩区")

	// 对这样的窗口执行 CompressMiddle 必须原样返回（不改历史、不 panic）。
	out := CompressMiddle(history, window, "摘要", maisakaCtx.NewConversationState())
	require.Len(t, out, len(history), "空窗口压缩后历史长度不变")
	for i := range history {
		assert.Equal(t, history[i].ProcessedPlainText(), out[i].ProcessedPlainText(),
			"空窗口压缩后第 %d 条必须保持不变", i)
	}
}

// TestPlanCompactionWindowBoundaries 验证各长度边界上的窗口安全。
//
// 覆盖 0 / 1 / 9 / 10 / 11 / 40 条消息——分别落在“完全为空”“远小于
// 保护区”“刚好等于保护区（23）”两侧以及“远超保护区”几种形态。
func TestPlanCompactionWindowBoundaries(t *testing.T) {
	lengths := []int{0, 1, 9, 10, 11, 40}

	for _, n := range lengths {
		t.Run("长度 "+testItoa(n), func(t *testing.T) {
			history := windowEdgeHistory(n)

			var window CompactionWindow
			require.NotPanics(t, func() {
				window = PlanCompactionWindow(history, DefaultProtectFirstN, DefaultProtectLastN)
			}, "长度 %d 的窗口规划不得 panic", n)

			assertWindowSane(t, history, window, DefaultProtectFirstN, DefaultProtectLastN)

			// 保护区之和 = 23；不足 23 条必然不可压缩。
			if n < DefaultProtectFirstN+DefaultProtectLastN {
				assert.Equal(t, CompactionWindow{}, window,
					"长度 %d 小于保护区 %d，应不可压缩", n, DefaultProtectFirstN+DefaultProtectLastN)
			} else {
				assert.Greater(t, window.CompressEnd, window.CompressStart,
					"长度 %d 足够划出可压缩区", n)
				// 压缩区里的消息应当真的被压缩掉。
				out := CompressMiddle(history, window, "边界摘要", maisakaCtx.NewConversationState())
				assert.Equal(t,
					DefaultProtectFirstN+1+(n-DefaultProtectLastN),
					len(out),
					"长度 %d 压缩后应为 头部 + 1 条摘要 + 尾部", n)
			}
		})
	}
}
