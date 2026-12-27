package debounce

// 防抖批次的生命周期测试（debounce 包）。
//
// 两个关键行为：
//  1. **连珠消息必须被合并成一批**：一串连续消息只开一个批次，
//     等到「安静下来」再一次性回复；整批等待受 8 秒上限约束。
//  2. **取消必须真的停掉待发回复**：Consume / Reset 清掉待发批次，
//     ctx 取消时等待方必须被唤醒为「没有变化」而不是触发发送。

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDebounceCoalescesBurstIntoOneBatch 验证连珠消息被合并成一批。
//
// 表驱动覆盖四种连珠形态：同人连发、换人连发、超长连发（触发 8 秒上限）、
// 以及批次到期后再来一条。核心断言：
//   - 整串消息只开**一个**批次（只有第一次的规则说明里出现「开批」）；
//   - 截止时间永远不超过「首条 + 整批上限」，不会无限续长；
//   - 截止时间符合逐条推算出来的期望值。
func TestDebounceCoalescesBurstIntoOneBatch(t *testing.T) {
	cases := []struct {
		name              string
		authors           []string
		times             []float64
		wantDeadline      float64
		wantLastReason    string
		wantBatchesOpened int
	}{
		{
			name:              "同人连发五条",
			authors:           []string{"u1", "u1", "u1", "u1", "u1"},
			times:             []float64{100, 101, 102, 103, 104},
			wantDeadline:      106, // 104 + 同人续发 2 秒
			wantLastReason:    "同人续发",
			wantBatchesOpened: 1,
		},
		{
			name:              "换人连发三条",
			authors:           []string{"u1", "u2", "u3"},
			times:             []float64{100, 100.5, 100.9},
			wantDeadline:      101.4, // 100.9 + 换人 0.5 秒
			wantLastReason:    "换人",
			wantBatchesOpened: 1,
		},
		{
			name: "同人长连发触发整批 8 秒上限",
			authors: []string{
				"u1", "u1", "u1", "u1", "u1", "u1", "u1", "u1",
			},
			times:             []float64{100, 101, 102, 103, 104, 105, 106, 107},
			wantDeadline:      108, // 首条 100 + 整批上限 8
			wantLastReason:    "受整批 8 秒上限限制",
			wantBatchesOpened: 1,
		},
		{
			name: "批次到期后不再延长",
			authors: []string{
				"u1", "u1", "u1", "u1", "u1", "u1", "u1", "u1", "u1",
			},
			times:             []float64{100, 101, 102, 103, 104, 105, 106, 107, 108},
			wantDeadline:      108,
			wantLastReason:    "批次已到期，不再延长等待",
			wantBatchesOpened: 1,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			d := NewMessageDebouncer()

			var (
				batchesOpened int
				lastReason    string
				deadlines     []float64
			)
			for i := range tc.times {
				now := tc.times[i]
				reason := d.Observe(ObserveInput{
					Author:     tc.authors[i],
					ReceivedAt: now,
					WallTime:   now,
					Now:        now,
					Mode:       ModeNatural,
				})
				if strings.Contains(reason, "开批") {
					batchesOpened++
				}
				lastReason = reason

				deadline, ok := d.Deadline()
				require.True(t, ok, "第 %d 条消息后应设置截止时间", i+1)
				deadlines = append(deadlines, deadline)
			}

			// 整串消息只开一个批次：连珠消息被合并成一次回复。
			assert.Equal(t, tc.wantBatchesOpened, batchesOpened,
				"连珠消息必须合并成一个批次，不应每条都开一批")

			// 截止时间不得超过「首条 + 整批上限」，否则会无限续长。
			first := tc.times[0]
			for i, deadline := range deadlines {
				assert.LessOrEqual(t, deadline, first+BatchLimit,
					"第 %d 条消息的截止时间超过了整批上限", i+1)
			}

			deadline, ok := d.Deadline()
			require.True(t, ok)
			assert.Equal(t, tc.wantDeadline, deadline, "最终截止时间不符")
			assert.Contains(t, lastReason, tc.wantLastReason, "规则说明不符：%s", lastReason)
		})
	}
}

// TestDebounceCancelStopsPendingReply 验证取消真的停掉待发回复。
//
// 表驱动覆盖三种取消方式：
//   - Consume：本批消息已收走 → 不应再有待发批次；
//   - Reset：会话关闭 → 全部状态清空，不应再有待发批次；
//   - ctx 取消：等待方必须立刻返回「没有变化」，不得触发发送。
//
// 取消之后再来一条消息必须**开新批次**（而不是续发已被取消的那一批）。
func TestDebounceCancelStopsPendingReply(t *testing.T) {
	cases := []struct {
		name             string
		cancel           func(t *testing.T, d *MessageDebouncer)
		wantDeadlineGone bool
		// wantNewBatch 为真表示取消后必须重新开一批（而不是续发旧批次）。
		wantNewBatch bool
	}{
		{
			name: "Consume 取消待发批次",
			cancel: func(t *testing.T, d *MessageDebouncer) {
				d.Consume()
			},
			wantDeadlineGone: true,
			wantNewBatch:     true,
		},
		{
			name: "Reset 取消待发批次",
			cancel: func(t *testing.T, d *MessageDebouncer) {
				d.Reset()
			},
			wantDeadlineGone: true,
			wantNewBatch:     true,
		},
		{
			name: "等待期间 ctx 取消",
			cancel: func(t *testing.T, d *MessageDebouncer) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				assert.False(t, d.Wait(ctx), "ctx 取消时等待方必须返回「没有变化」")
			},
			// ctx 取消只终止等待，不清防抖状态（状态由 Consume/Reset 负责），
			// 因此批次仍在、截止时间也不变。
			wantDeadlineGone: false,
			wantNewBatch:     false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			d := NewMessageDebouncer()

			// 先制造一个待发批次。
			d.Observe(ObserveInput{
				Author: "u1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeNatural,
			})
			deadline, ok := d.Deadline()
			require.True(t, ok, "应先有待发批次")
			require.Equal(t, 102.0, deadline)

			tc.cancel(t, d)

			_, stillPending := d.Deadline()
			assert.Equal(t, !tc.wantDeadlineGone, stillPending,
				"取消后的待发批次状态不符")

			if !tc.wantNewBatch {
				// ctx 取消不清状态：批次仍在，截止时间也不变。
				deadline, ok := d.Deadline()
				require.True(t, ok)
				assert.Equal(t, 102.0, deadline, "ctx 取消不应改动截止时间")
				return
			}

			// 取消之后再来一条消息必须开新批次，而不是续发已被取消的那一批。
			reason := d.Observe(ObserveInput{
				Author: "u1", ReceivedAt: 200, WallTime: 200, Now: 200, Mode: ModeNatural,
			})
			assert.Contains(t, reason, "开批", "取消后应重新开一批：%s", reason)
			assert.NotContains(t, reason, "续发", "取消后不应续发旧批次：%s", reason)

			newDeadline, ok := d.Deadline()
			require.True(t, ok, "新批次应设置截止时间")
			assert.Equal(t, 202.0, newDeadline, "新批次的截止时间应按安静开批重新计算")
		})
	}
}
