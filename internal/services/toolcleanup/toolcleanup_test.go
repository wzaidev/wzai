package toolcleanup

// 工具记录维护收尾任务的单元测试（toolcleanup.go）。
//
// 覆盖：状态读写往返（含统计字段）、并发保存的幂等性、
// 以及超期记录的清理。

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

// newTestDB 建立一个临时数据库。
func newTestDB(t *testing.T) {
	t.Helper()
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "toolcleanup.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
}

// countTasks 统计维护任务行数。
func countTasks(t *testing.T) int64 {
	t.Helper()
	gdb, err := db.Get()
	require.NoError(t, err)
	var n int64
	require.NoError(t, gdb.Model(&db.OneTimeMaintenanceTask{}).Count(&n).Error)
	return n
}

// TestGetStateDefaultsToDone 验证没有记录时状态是「已完成」。
func TestGetStateDefaultsToDone(t *testing.T) {
	newTestDB(t)
	state, err := GetState(context.Background())
	require.NoError(t, err)
	assert.Equal(t, phaseDone, state.Phase)
	assert.Equal(t, statusDone, state.Status)
}

// TestSaveAndGetStateRoundTrip 验证状态（含统计字段）能原样读回。
func TestSaveAndGetStateRoundTrip(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()

	require.NoError(t, SaveState(ctx, &MaintenanceTaskState{
		Phase:          phaseAwaitingVacuum,
		Status:         statusRunning,
		CursorID:       42,
		ScannedRecords: 100,
		UpdatedRecords: 7,
	}, false, ""))

	state, err := GetState(ctx)
	require.NoError(t, err)
	assert.Equal(t, phaseAwaitingVacuum, state.Phase)
	assert.Equal(t, statusRunning, state.Status)
	assert.Equal(t, int64(42), state.CursorID)
	assert.Equal(t, 100, state.ScannedRecords, "扫描数应被保存并读回")
	assert.Equal(t, 7, state.UpdatedRecords, "更新数应被保存并读回")
}

// TestSaveStateUpdatesExisting 验证重复保存是更新而不是新增行。
func TestSaveStateUpdatesExisting(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()

	require.NoError(t, SaveState(ctx, &MaintenanceTaskState{Phase: phaseAwaitingVacuum, Status: statusRunning}, false, ""))
	require.NoError(t, SaveState(ctx, &MaintenanceTaskState{Phase: phaseDone, Status: statusDone}, true, ""))

	assert.Equal(t, int64(1), countTasks(t), "同一任务只应有一行")
	state, err := GetState(ctx)
	require.NoError(t, err)
	assert.Equal(t, phaseDone, state.Phase)
	assert.Equal(t, statusDone, state.Status)
}

// TestSaveStateConcurrent 验证并发保存不会撞主键、也不会报错。
func TestSaveStateConcurrent(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = SaveState(ctx, &MaintenanceTaskState{
				Phase:    phaseAwaitingVacuum,
				Status:   statusRunning,
				CursorID: int64(i),
			}, false, "")
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		assert.NoError(t, err, "并发保存 #%d 不应报错", i)
	}
	assert.Equal(t, int64(1), countTasks(t), "并发保存后只应有一行")
}

// TestSaveStateNil 验证空状态被拒绝而不是 panic。
func TestSaveStateNil(t *testing.T) {
	newTestDB(t)
	assert.Error(t, SaveState(context.Background(), nil, false, ""))
}

// TestRunStartupVacuumIfNeeded 验证启动时的 VACUUM 收尾流程。
//
// 没有维护记录时状态是「已完成」，不应该再跑一次 VACUUM。
func TestRunStartupVacuumIfNeeded(t *testing.T) {
	newTestDB(t)
	done, err := RunStartupVacuumIfNeeded(context.Background())
	require.NoError(t, err)
	assert.True(t, done, "没有待完成的维护任务时应报告已完成")
}

// TestCleanupOldRecords 验证超期记录被清理、新记录保留。
func TestCleanupOldRecords(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	gdb, err := db.Get()
	require.NoError(t, err)

	old := db.ToolRecord{ToolID: "old", Timestamp: time.Now().AddDate(0, 0, -40), SessionID: "s1"}
	fresh := db.ToolRecord{ToolID: "fresh", Timestamp: time.Now(), SessionID: "s1"}
	require.NoError(t, gdb.Create(&old).Error)
	require.NoError(t, gdb.Create(&fresh).Error)

	removed, err := CleanupOldRecords(ctx, 30)
	require.NoError(t, err)
	assert.Equal(t, int64(1), removed, "只应清理超期记录")

	var left int64
	require.NoError(t, gdb.Model(&db.ToolRecord{}).Count(&left).Error)
	assert.Equal(t, int64(1), left, "新记录应保留")
}

// TestCleanupOldRecordsDefaultRetention 验证默认保留天数。
func TestCleanupOldRecordsDefaultRetention(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)

	// 20 天前的记录：默认保留 30 天时不该被清理。
	mid := db.ToolRecord{ToolID: "mid", Timestamp: time.Now().AddDate(0, 0, -20), SessionID: "s1"}
	require.NoError(t, gdb.Create(&mid).Error)

	removed, err := CleanupOldRecords(context.Background(), 0)
	require.NoError(t, err)
	assert.Equal(t, int64(0), removed)
}
