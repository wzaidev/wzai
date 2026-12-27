package telemetry

// 遥测服务的单元测试（telemetry.go）。
//
// 重点是 CollectOnlineTimeSince 的**区间裁剪**：
// 查询条件是「结束时间 >= since」，会取到跨越 since 的区间，
// 必须把起点裁到 since，否则统计出的在线时长会把 since 之前的时间也算进去。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

// newTestDB 建立一个临时数据库。
func newTestDB(t *testing.T) {
	t.Helper()
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "telemetry.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
}

// assertTimeEqual 比较两个时刻是否指向同一瞬间。
//
// 不能直接用 assert.Equal：time.Time 内部带 location 指针，
// SQLite 读回来的 location 可能与写入时不同（但其实是同一瞬间）。
func assertTimeEqual(t *testing.T, want, got time.Time, msg string) {
	t.Helper()
	assert.True(t, want.Equal(got), "%s: 期望 %s，实际 %s", msg, want, got)
}

// TestBuildStatsPayload 验证统计载荷的字段。
func TestBuildStatsPayload(t *testing.T) {
	start := time.Date(2026, 11, 12, 10, 0, 0, 0, time.Local)
	end := start.Add(90 * time.Second)
	payload := BuildStatsPayload(context.Background(), start, end)
	require.NotNil(t, payload)
	assert.Equal(t, 2, payload.SchemaVersion)
	assert.Equal(t, start, payload.PeriodStart)
	assert.Equal(t, end, payload.PeriodEnd)
	assert.Equal(t, 90, payload.Seconds)
}

// TestCollectOnlineTimeSinceClipsCrossingInterval 验证跨越 since 的区间会被裁剪。
func TestCollectOnlineTimeSinceClipsCrossingInterval(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)

	base := time.Date(2026, 11, 12, 10, 0, 0, 0, time.Local)
	// 10:00 → 11:00，跨越 since=10:30。
	require.NoError(t, gdb.Create(&db.OnlineTime{
		Timestamp:      base,
		StartTimestamp: base,
		EndTimestamp:   base.Add(time.Hour),
	}).Error)

	since := base.Add(30 * time.Minute)
	spans, err := CollectOnlineTimeSince(context.Background(), since)
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assertTimeEqual(t, since, spans[0][0], "起点应被裁剪到 since")
	assertTimeEqual(t, base.Add(time.Hour), spans[0][1], "终点保持不变")
}

// TestCollectOnlineTimeSinceExcludesEarlierIntervals 验证完全早于 since 的区间被排除。
func TestCollectOnlineTimeSinceExcludesEarlierIntervals(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)

	base := time.Date(2026, 11, 12, 10, 0, 0, 0, time.Local)
	require.NoError(t, gdb.Create(&db.OnlineTime{
		Timestamp:      base,
		StartTimestamp: base,
		EndTimestamp:   base.Add(10 * time.Minute),
	}).Error)

	since := base.Add(time.Hour)
	spans, err := CollectOnlineTimeSince(context.Background(), since)
	require.NoError(t, err)
	assert.Empty(t, spans)
}

// TestCollectOnlineTimeSinceKeepsLaterIntervals 验证完全晚于 since 的区间原样返回。
func TestCollectOnlineTimeSinceKeepsLaterIntervals(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)

	base := time.Date(2026, 11, 12, 10, 0, 0, 0, time.Local)
	require.NoError(t, gdb.Create(&db.OnlineTime{
		Timestamp:      base.Add(2 * time.Hour),
		StartTimestamp: base.Add(2 * time.Hour),
		EndTimestamp:   base.Add(3 * time.Hour),
	}).Error)

	since := base.Add(time.Hour)
	spans, err := CollectOnlineTimeSince(context.Background(), since)
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assertTimeEqual(t, base.Add(2*time.Hour), spans[0][0], "起点")
	assertTimeEqual(t, base.Add(3*time.Hour), spans[0][1], "终点")
}
