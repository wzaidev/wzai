package maisaka

// 压缩窗口规划的边界回归测试（compaction_tokens.go PlanCompactionWindow）。
//
// 这是**崩溃防护**：窗口规划要在各种历史长度下都不能给出反转/越界的区间。
// 短会话（长度接近或小于「头部保护 3 + 尾部保护 20 = 23」）是以前从没被
// 覆盖过的路径 —— 那里曾经连 `isPrunedToolResult` 都是未定义状态。
//
// 这里的构造复用同包已有的 wiringUserMsg（compaction_wiring_test.go）。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

// guardBuildHistory 造一条长度为 n 的历史。
func guardBuildHistory(n int) []maisakaCtx.Message {
	out := make([]maisakaCtx.Message, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, wiringUserMsg(i))
	}
	return out
}

// TestPlanCompactionWindowNeverInverts 验证窗口在任何历史长度下都不反转、不越界。
func TestPlanCompactionWindowNeverInverts(t *testing.T) {
	lengths := []int{0, 1, 2, 3, 9, 10, 11, 20, 21, 22, 23, 24, 25, 40, 100}
	for _, n := range lengths {
		t.Run("", func(t *testing.T) {
			history := guardBuildHistory(n)
			require.Len(t, history, n)

			window := PlanCompactionWindow(history, DefaultProtectFirstN, DefaultProtectLastN)

			assert.GreaterOrEqual(t, window.CompressStart, 0, "起点不能为负 (len=%d)", n)
			assert.LessOrEqual(t, window.CompressEnd, n, "终点不能越界 (len=%d)", n)
			assert.LessOrEqual(t, window.CompressStart, window.CompressEnd,
				"窗口不能反转 (len=%d): start=%d end=%d", n, window.CompressStart, window.CompressEnd)
		})
	}
}

// TestPlanCompactionWindowShortHistoryHasNoWindow 验证短会话不产生压缩窗口。
//
// 头尾保护区之和是 3 + 20 = 23；历史不够长时留不出可压缩区，
// 此时必须返回空窗口（而不是硬凑一个会切坏上下文的区间）。
func TestPlanCompactionWindowShortHistoryHasNoWindow(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 9, 20, 22, 23} {
		history := guardBuildHistory(n)
		window := PlanCompactionWindow(history, DefaultProtectFirstN, DefaultProtectLastN)
		assert.Equal(t, CompactionWindow{}, window,
			"历史长度 %d 不足以留出可压缩区，应返回空窗口", n)
	}
}

// TestPlanCompactionWindowLongHistoryHasWindow 验证长会话能规划出合法窗口。
func TestPlanCompactionWindowLongHistoryHasWindow(t *testing.T) {
	history := guardBuildHistory(40)
	window := PlanCompactionWindow(history, DefaultProtectFirstN, DefaultProtectLastN)

	require.NotEqual(t, CompactionWindow{}, window, "长历史应能规划出窗口")
	assert.GreaterOrEqual(t, window.CompressStart, DefaultProtectFirstN,
		"压缩区不能侵入头部保护区")
	assert.LessOrEqual(t, window.CompressEnd, len(history)-DefaultProtectLastN,
		"压缩区不能侵入尾部保护区")
	assert.Less(t, window.CompressStart, window.CompressEnd, "压缩区应非空")
}

// TestPlanCompactionWindowRespectsExplicitProtections 验证显式保护区被尊重。
func TestPlanCompactionWindowRespectsExplicitProtections(t *testing.T) {
	history := guardBuildHistory(30)
	window := PlanCompactionWindow(history, 2, 3)

	require.NotEqual(t, CompactionWindow{}, window)
	assert.GreaterOrEqual(t, window.CompressStart, 2, "头部保护区应被尊重")
	assert.LessOrEqual(t, window.CompressEnd, len(history)-3, "尾部保护区应被尊重")
}

// TestPlanCompactionWindowNilMessageInHistory 验证历史里有 nil 消息也不会 panic。
func TestPlanCompactionWindowNilMessageInHistory(t *testing.T) {
	history := guardBuildHistory(30)
	history[5] = nil
	assert.NotPanics(t, func() {
		window := PlanCompactionWindow(history, DefaultProtectFirstN, DefaultProtectLastN)
		assert.GreaterOrEqual(t, window.CompressStart, 0)
		assert.LessOrEqual(t, window.CompressEnd, len(history))
	})
}
