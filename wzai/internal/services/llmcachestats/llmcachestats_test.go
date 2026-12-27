package llmcachestats

// prompt cache 统计记录器的单元测试（llmcachestats.go）。
//
// 覆盖：聚合、快照顺序稳定、表有界（不会无限增长）、并发记录安全。

import (
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRecordAggregates 验证同一键的多次记录会累加。
func TestRecordAggregates(t *testing.T) {
	r := NewRecorder()
	r.Record("planner", "chat", "deepseek-chat", "s1", 1000, 400, 600, true)
	r.Record("planner", "chat", "deepseek-chat", "s1", 2000, 800, 1200, true)

	snap := r.Snapshot()
	require.Len(t, snap, 1)
	s := snap[0]
	assert.Equal(t, "planner", s.TaskName)
	assert.Equal(t, "chat", s.RequestType)
	assert.Equal(t, "deepseek-chat", s.ModelName)
	assert.Equal(t, "s1", s.SessionID)
	assert.Equal(t, 2, s.Calls)
	assert.Equal(t, 2, s.CacheReportedCalls)
	assert.Equal(t, 3000, s.PromptTokens)
	assert.Equal(t, 1200, s.CacheHitTokens)
	assert.Equal(t, 1800, s.CacheMissTokens)
}

// TestRecordCacheNotReported 验证未上报缓存时计数不增长。
func TestRecordCacheNotReported(t *testing.T) {
	r := NewRecorder()
	r.Record("memory", "recall", "m", "s1", 100, 0, 0, false)
	snap := r.Snapshot()
	require.Len(t, snap, 1)
	assert.Equal(t, 1, snap[0].Calls)
	assert.Equal(t, 0, snap[0].CacheReportedCalls)
}

// TestSnapshotOrderStable 验证快照顺序稳定。
//
// map 的遍历顺序是随机的：不排序的话每次拿到的顺序都不一样，
// 看板上的行会不停乱跳。
func TestSnapshotOrderStable(t *testing.T) {
	r := NewRecorder()
	r.Record("zeta", "chat", "m", "s1", 1, 0, 0, false)
	r.Record("alpha", "chat", "m", "s1", 1, 0, 0, false)
	r.Record("mid", "chat", "m", "s1", 1, 0, 0, false)

	var first []string
	for i := 0; i < 20; i++ {
		snap := r.Snapshot()
		require.Len(t, snap, 3)
		names := []string{snap[0].TaskName, snap[1].TaskName, snap[2].TaskName}
		if i == 0 {
			first = names
			assert.Equal(t, []string{"alpha", "mid", "zeta"}, names, "应按任务名排序")
			continue
		}
		assert.Equal(t, first, names, "多次取快照的顺序应一致")
	}
}

// TestRecorderBounded 验证统计表不会无限增长。
//
// 统计键里带 sessionID，而会话数没有上限 —— 不加限制就是内存泄漏。
func TestRecorderBounded(t *testing.T) {
	r := NewRecorder()
	total := maxRecorderEntries + 200
	for i := 0; i < total; i++ {
		r.Record("planner", "chat", "m", "sess-"+strconv.Itoa(i), 1, 0, 0, false)
	}
	snap := r.Snapshot()
	assert.LessOrEqual(t, len(snap), maxRecorderEntries, "统计表必须有界")
	assert.Greater(t, len(snap), 0)
}

// TestRecordConcurrent 验证并发记录安全。
func TestRecordConcurrent(t *testing.T) {
	r := NewRecorder()
	const n = 100
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Record("planner", "chat", "m", "s1", 100, 10, 90, true)
		}()
	}
	wg.Wait()

	snap := r.Snapshot()
	require.Len(t, snap, 1)
	assert.Equal(t, n, snap[0].Calls)
	assert.Equal(t, n*100, snap[0].PromptTokens)
}
