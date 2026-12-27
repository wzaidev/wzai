// Package toolcleanup 提供工具记录维护收尾任务。
//
// 对应 Python 版 src/services/tool_record_cleanup_service.py：
//   - 一次性维护任务状态机
//   - 启动早期执行待完成的 VACUUM
package toolcleanup

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
	"gorm.io/gorm/clause"
)

// 日志器。
var log = logger.Get("tool_record_cleanup_service")

const (
	taskName            = "tool_record_prompt_payload_cleanup_v1"
	phaseAwaitingVacuum = "awaiting_vacuum"
	phaseDone           = "done"
	statusRunning       = "running"
	statusDone          = "done"
	statusFailed        = "failed"
)

// MaintenanceTaskState 是一次性维护任务状态。
type MaintenanceTaskState struct {
	Phase          string
	Status         string
	CursorID       int64
	ScannedRecords int
	UpdatedRecords int
}

// taskStats 是维护任务的统计信息，序列化后存进 stats_json 列。
type taskStats struct {
	ScannedRecords int `json:"scanned_records"`
	UpdatedRecords int `json:"updated_records"`
}

// GetState 读取维护任务状态。
func GetState(ctx context.Context) (*MaintenanceTaskState, error) {
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	var task db.OneTimeMaintenanceTask
	result := gdb.WithContext(ctx).Where("task_name = ?", taskName).First(&task)
	if result.Error != nil {
		if db.IsNotFound(result.Error) {
			return &MaintenanceTaskState{Phase: phaseDone, Status: statusDone}, nil
		}
		return nil, result.Error
	}
	state := &MaintenanceTaskState{
		Phase:    task.Phase,
		Status:   task.Status,
		CursorID: task.CursorID,
	}
	// 统计信息存在 stats_json 里；解析失败不应该让整个状态读不出来，
	// 统计只是附加信息，坏了就当没有。
	var stats taskStats
	if task.StatsJSON != "" && json.Unmarshal([]byte(task.StatsJSON), &stats) == nil {
		state.ScannedRecords = stats.ScannedRecords
		state.UpdatedRecords = stats.UpdatedRecords
	}
	return state, nil
}

// SaveState 保存维护任务状态。
//
// 「保存」必须能并发安全地调用：先查后写在两个 goroutine 同时保存时
// 会撞上 task_name 的主键约束，后到的那个直接失败。
// 这里改成：先 UPDATE，没有命中再 INSERT，INSERT 带 OnConflict(DoNothing)。
func SaveState(ctx context.Context, state *MaintenanceTaskState, completed bool, lastError string) error {
	if state == nil {
		return fmt.Errorf("维护任务状态为空")
	}
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	now := time.Now()
	statsJSON, err := json.Marshal(taskStats{
		ScannedRecords: state.ScannedRecords,
		UpdatedRecords: state.UpdatedRecords,
	})
	if err != nil {
		return fmt.Errorf("序列化维护任务统计失败: %w", err)
	}
	updates := map[string]any{
		"phase":      state.Phase,
		"status":     state.Status,
		"cursor_id":  state.CursorID,
		"stats_json": string(statsJSON),
		"updated_at": now,
	}
	if lastError != "" {
		updates["last_error"] = lastError
	}
	if completed {
		updates["completed_at"] = now
	}
	res := gdb.WithContext(ctx).Model(&db.OneTimeMaintenanceTask{}).
		Where("task_name = ?", taskName).
		Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return nil
	}
	// 不存在 → 插入（并发下别人先插进去时静默跳过）。
	task := db.OneTimeMaintenanceTask{
		TaskName:  taskName,
		Phase:     state.Phase,
		Status:    state.Status,
		CursorID:  state.CursorID,
		StatsJSON: string(statsJSON),
		UpdatedAt: now,
	}
	if lastError != "" {
		task.LastError = &lastError
	}
	if completed {
		task.CompletedAt = &now
	}
	if err := gdb.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&task).Error; err != nil {
		return err
	}
	return nil
}

// RunStartupVacuumIfNeeded 启动早期执行待完成的 VACUUM。
// 对应 Python 版 run_startup_tool_record_vacuum_if_needed。
func RunStartupVacuumIfNeeded(ctx context.Context) (bool, error) {
	state, err := GetState(ctx)
	if err != nil {
		return false, err
	}
	if state.Phase != phaseAwaitingVacuum {
		return state.Phase == phaseDone, nil
	}
	// 标记为运行中。
	state.Status = statusRunning
	if err := SaveState(ctx, state, false, ""); err != nil {
		return false, err
	}
	// 执行 VACUUM。
	gdb, err := db.Get()
	if err != nil {
		return false, err
	}
	if err := gdb.WithContext(ctx).Exec("VACUUM").Error; err != nil {
		errMsg := fmt.Sprintf("工具记录维护 VACUUM 失败: %v", err)
		state.Status = statusFailed
		// 记录失败状态时出错不能被吞掉：否则状态永远停在 running，
		// 下次启动会以为任务还在跑。原始错误仍然要返回给调用方。
		if saveErr := SaveState(ctx, state, false, errMsg); saveErr != nil {
			log.Warnf("记录工具记录维护失败状态时出错: %v", saveErr)
		}
		return false, fmt.Errorf("%s", errMsg)
	}
	// 标记完成。
	state.Phase = phaseDone
	state.Status = statusDone
	if err := SaveState(ctx, state, true, ""); err != nil {
		return false, err
	}
	log.Info("工具记录维护 VACUUM 完成")
	return true, nil
}

// CleanupOldRecords 清理超期的工具记录。
func CleanupOldRecords(ctx context.Context, retentionDays int) (int64, error) {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	gdb, err := db.Get()
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().AddDate(0, 0, -retentionDays)
	result := gdb.WithContext(ctx).Where("timestamp < ?", cutoff).Delete(&db.ToolRecord{})
	return result.RowsAffected, result.Error
}
