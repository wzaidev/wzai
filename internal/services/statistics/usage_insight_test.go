package statistics

// 用量洞察与统计看板的单元测试（usage_insight_impl.go）。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

// TestGenerateUsageReport 验证用量报告聚合与缓存命中率计算。
func TestGenerateUsageReport(t *testing.T) {
	dir := t.TempDir()
	gdb, err := db.OpenAt(filepath.Join(dir, "stats_test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	task := "planner"
	usage := db.ModelUsage{
		ModelName:            "deepseek-chat",
		SessionID:            "s1",
		TaskName:             &task,
		Timestamp:            time.Now(),
		PromptTokens:         1000,
		CompletionTokens:     200,
		TotalTokens:          1200,
		PromptCacheEnabled:   true,
		PromptCacheHitTokens: 500,
		// 各 provider 适配层的口径：miss = prompt - hit。
		PromptCacheMissTokens: 500,
		Cost:                  0.01,
		TimeCost:              1.5,
	}
	require.NoError(t, gdb.Create(&usage).Error)

	report, err := GenerateUsageReport(context.Background(), 7)
	require.NoError(t, err)
	assert.Equal(t, 1, report.TotalRequests)
	assert.Equal(t, 1000, report.PromptTokens)
	assert.Equal(t, 500, report.CacheHitTokens)
	// 命中率 = 500 / 1000 = 0.5
	// （PromptTokens 已经包含缓存命中的部分，所以分母不再额外加一次 cache）
	assert.InDelta(t, 0.5, report.OverallHitRate, 1e-4)
	assert.Len(t, report.Tasks, 1)
	assert.Equal(t, "planner", report.Tasks[0].TaskName)
	assert.Equal(t, 500, report.Tasks[0].CacheHitTokens)
	assert.InDelta(t, 0.5, report.Tasks[0].CacheHitRate, 1e-4)
}

// TestGenerateUsageReportEmptyDB 验证空数据库时安全返回空报告。
func TestGenerateUsageReportEmptyDB(t *testing.T) {
	dir := t.TempDir()
	_, err := db.OpenAt(filepath.Join(dir, "empty_stats.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	report, err := GenerateUsageReport(context.Background(), 7)
	require.NoError(t, err)
	assert.Equal(t, 0, report.TotalRequests)
	assert.Empty(t, report.Tasks)
}

// TestGenerateUsageReportCountsFailures 验证失败调用被正确计入失败数。
//
// 失败调用没有 token 用量，也不该产生费用；但它必须出现在请求数与失败数里，
// 否则「某个档位老是失败」在看板上是完全看不出来的。
func TestGenerateUsageReportCountsFailures(t *testing.T) {
	dir := t.TempDir()
	gdb, err := db.OpenAt(filepath.Join(dir, "failure_stats.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	task := "memory"
	ok := db.ModelUsage{
		ModelName:             "cheap-model",
		TaskName:              &task,
		Timestamp:             time.Now(),
		PromptTokens:          100,
		CompletionTokens:      10,
		Cost:                  0.001,
		TimeCost:              0.5,
		PromptCacheMissTokens: 100,
	}
	bad := db.ModelUsage{
		ModelName:    "cheap-model",
		TaskName:     &task,
		Timestamp:    time.Now(),
		Failed:       true,
		ErrorMessage: "connection reset",
	}
	require.NoError(t, gdb.Create(&ok).Error)
	require.NoError(t, gdb.Create(&bad).Error)

	report, err := GenerateUsageReport(context.Background(), 7)
	require.NoError(t, err)
	assert.Equal(t, 2, report.TotalRequests)
	assert.Equal(t, 1, report.TotalFailures)
	require.Len(t, report.Tasks, 1)
	assert.Equal(t, 2, report.Tasks[0].RequestCount)
	assert.Equal(t, 1, report.Tasks[0].FailureCount)
	// 失败调用不贡献 token 与费用。
	assert.Equal(t, 100, report.Tasks[0].PromptTokens)
	assert.Equal(t, 0.001, report.Tasks[0].EstimatedUSD)
}

// TestGenerateUsageReportTasksSorted 验证任务列表顺序稳定。
//
// map 遍历顺序是随机的，不排序的话看板上的行每次刷新都在乱跳。
func TestGenerateUsageReportTasksSorted(t *testing.T) {
	dir := t.TempDir()
	gdb, err := db.OpenAt(filepath.Join(dir, "sorted_stats.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	for _, name := range []string{"utils", "memory", "approval", "compression"} {
		task := name
		require.NoError(t, gdb.Create(&db.ModelUsage{
			ModelName: "m",
			TaskName:  &task,
			Timestamp: time.Now(),
			Cost:      0.001,
			TimeCost:  0.1,
		}).Error)
	}

	report, err := GenerateUsageReport(context.Background(), 7)
	require.NoError(t, err)
	require.Len(t, report.Tasks, 4)
	got := []string{report.Tasks[0].TaskName, report.Tasks[1].TaskName,
		report.Tasks[2].TaskName, report.Tasks[3].TaskName}
	assert.Equal(t, []string{"approval", "compression", "memory", "utils"}, got)
}

// TestCacheHitRate 验证缓存命中率的边界情况。
func TestCacheHitRate(t *testing.T) {
	cases := []struct {
		name          string
		prompt, cache int
		miss          int
		want          float64
	}{
		{"全命中", 100, 100, 0, 1.0},
		{"一半命中", 1000, 500, 500, 0.5},
		{"全未命中", 1000, 0, 1000, 0.0},
		{"无数据", 0, 0, 0, 0.0},
		{"prompt 缺失时退回 cache+miss", 0, 30, 70, 0.3},
		{"cache 超过 prompt 时被夹住", 100, 150, 0, 1.0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.InDelta(t, c.want, cacheHitRate(c.prompt, c.cache, c.miss), 1e-6)
		})
	}
}
