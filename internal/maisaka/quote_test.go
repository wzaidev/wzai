package maisaka

// 引用计数（quote.Counter）在**maisaka** 包视角下的行为测试。
//
// 这两个测试针对的是"引用计数被当成一个可安全共享的 store"这一用法：
//   - Snapshot 返回的快照是**调用方持有的值**，调用方改它不能影响计数器；
//   - Record 与 Snapshot 可能并发（消息泵 vs 推理轮），必须线程安全，
//     且计数精确（不丢更新）。
//
// 注意：quote.Counter 实现在 wzai/internal/maisaka/quote 子包里，
// 这里从外层包验证"它在宿主里的实际用法"。

import (
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/maisaka/quote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quoteTestNow 是固定时间基准，避免测试依赖真实时钟。
var quoteTestNow = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// TestQuoteMutationDoesNotAffectStoredQuote 验证快照被调用方改写后不影响已存状态。
//
// 场景：拿一份 Snapshot 快照 → 调用方把里面的字段改得面目全非
// （这是很常见的用法：拿快照算概率后随手填 0）→ 再取一次快照，
// 必须仍然是**原始值**，不能被上一次的改写污染。
func TestQuoteMutationDoesNotAffectStoredQuote(t *testing.T) {
	counter := quote.NewCounter("s1")

	counter.Record("m1", "u1", quoteTestNow, nil, false)
	counter.Record("m2", "u2", quoteTestNow.Add(5*time.Second), nil, false)

	first := counter.Snapshot("m1", &quoteTestNow)
	require.NotNil(t, first, "m1 应有快照")
	require.NotNil(t, first.TargetDistance, "m1 应在窗口内")

	// 记录原始值，供后续比对。
	origDistance := *first.TargetDistance
	origSender := first.PreviousSenderID
	origBurst := first.PreviousBurst
	origSeconds := first.PreviousSeconds

	// 调用方拿到快照后任意改写——这是使用方的自由，不能影响计数器内部状态。
	first.TargetDistance = nil
	first.PreviousSenderID = "被篡改的发送者"
	first.PreviousBurst = -999
	first.PreviousSeconds = -42

	// 再取一次快照：必须与原始值一致。
	second := counter.Snapshot("m1", &quoteTestNow)
	require.NotNil(t, second, "再次取快照应成功")
	require.NotNil(t, second.TargetDistance, "距离不应被上一次的改写清空")
	assert.Equal(t, origDistance, *second.TargetDistance, "距离不应被调用方改写影响")
	assert.Equal(t, origSender, second.PreviousSenderID, "上一发送者不应被调用方改写影响")
	assert.Equal(t, origBurst, second.PreviousBurst, "连续条数不应被调用方改写影响")
	assert.Equal(t, origSeconds, second.PreviousSeconds, "时间差不应被调用方改写影响")

	// 两次快照本身也必须是**不同指针**（不是共享同一份结构体）。
	assert.NotSame(t, first, second, "每次快照都应返回独立副本，不能共享同一结构体")

	// 改写距离指针指向的值也不能影响计数器。
	*second.TargetDistance = 12345
	third := counter.Snapshot("m1", &quoteTestNow)
	require.NotNil(t, third.TargetDistance)
	assert.Equal(t, origDistance, *third.TargetDistance, "指针指向的值也不应被调用方改写影响")
}

// TestQuoteStoreConcurrentAccessIsSafe 验证并发 Record/Snapshot 安全且计数精确。
//
// 这对应真实用法：Runtime.ingestMessage（消息泵）在持 rt.mu 时调 Record，
// 而 Runtime.GetReplyQuoteContext（推理轮）**不持** rt.mu 就调 Snapshot——
// 两者可能并发。没有锁的话就是数据竞争（-race 会报），而且
// map 写入与读取并发会直接 panic（fatal error: concurrent map writes）。
//
// 断言：并发写入 N 条不重复的消息后，计数必须**精确**（不丢更新），
// 且并发读快照不 panic、不报 race。
func TestQuoteStoreConcurrentAccessIsSafe(t *testing.T) {
	counter := quote.NewCounter("s1")

	const (
		writers        = 8
		perWriter      = 10
		total          = writers * perWriter
		concurrentRead = 4
	)
	// 注意：计数器只保留最近 100 条（quote.Counter 的窗口上限），
	// 所以这里的总数必须 ≤ 100，否则最早的消息会被正常淘汰掉，
	// 那不是并发缺陷。

	var wg sync.WaitGroup

	// 并发写入：每个 writer 用自己的 ID 前缀，避免重复记录干扰计数。
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				id := "w" + testItoa(worker) + "-m" + testItoa(i)
				counter.Record(id, "u1", quoteTestNow, nil, false)
			}
		}(w)
	}

	// 并发读取：一边写一边取快照，模拟"推理轮在消息泵写入过程中读快照"。
	readErr := make(chan error, concurrentRead)
	for r := 0; r < concurrentRead; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				ctx := counter.Snapshot("w0-m0", &quoteTestNow)
				if ctx == nil {
					// 目标可能还没被写入，属正常情况。
					continue
				}
				if ctx.TargetDistance != nil && *ctx.TargetDistance < 0 {
					readErr <- assert.AnError
					return
				}
			}
		}()
	}

	wg.Wait()
	close(readErr)
	for err := range readErr {
		require.NoError(t, err, "并发读取不得产生非法快照")
	}

	// 计数必须精确：total 条不重复的消息，每条都应能被查到
	//（总数 ≤ 窗口上限 100，不会被淘汰）。
	for w := 0; w < writers; w++ {
		for i := 0; i < perWriter; i++ {
			id := "w" + testItoa(w) + "-m" + testItoa(i)
			ctx := counter.Snapshot(id, &quoteTestNow)
			require.NotNil(t, ctx, "消息 %s 应已记录", id)
			require.NotNil(t, ctx.TargetDistance, "消息 %s 应在最近 100 条窗口内", id)
		}
	}

	// 不丢更新：序号必须**连续**（恰好覆盖 0..total-1，不重不漏）。
	//
	// 快照里的距离 = 当前序号 - 该消息的序号，所以把所有消息的距离
	// 收集起来排序后，应当正好是 0,1,2,...,total-1。
	// 若并发写入丢了更新（sequence 被少加了几次），就会出现空洞或重复。
	distances := make([]int, 0, total)
	for w := 0; w < writers; w++ {
		for i := 0; i < perWriter; i++ {
			id := "w" + testItoa(w) + "-m" + testItoa(i)
			ctx := counter.Snapshot(id, &quoteTestNow)
			require.NotNil(t, ctx, "消息 %s 应已记录", id)
			require.NotNil(t, ctx.TargetDistance, "消息 %s 应在最近 100 条窗口内", id)
			assert.GreaterOrEqual(t, *ctx.TargetDistance, 0, "距离不得为负")
			assert.LessOrEqual(t, *ctx.TargetDistance, total-1, "距离不得超过已记录总数")
			distances = append(distances, *ctx.TargetDistance)
		}
	}
	sort.Ints(distances)
	for i, d := range distances {
		assert.Equal(t, i, d,
			"序号必须连续覆盖 0..%d（不丢更新）；第 %d 个距离为 %d", total-1, i, d)
	}
}
