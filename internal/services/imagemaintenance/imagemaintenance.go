// Package imagemaintenance 提供图片存储路径一次性规整任务。
//
// 对应 Python 版 src/services/image_path_maintenance_service.py：
//   - 一次性维护任务状态机
//   - 把旧格式路径规整为新格式
//
// 新格式：<实例目录>/data/images/<hash>.<ext>（见 imagesystem.imagePath）。
// 旧格式是升级前的实例目录下的绝对路径；实例目录变了以后，
// images.full_path 里存的就是失效路径 —— 图片明明在磁盘上，却查不到。
//
// 规整策略：**文件名保持不变，只把目录归位**。
// 文件内容按 hash 寻址，文件名就是 hash+扩展名，改名等于换图；
// 而目录是可以安全重建的。
package imagemaintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
)

// 日志器。
var log = logger.Get("image_path_maintenance_service")

const (
	taskName       = "image_storage_path_normalization_v1"
	phaseNormalize = "normalize"
	phaseDone      = "done"
	statusPending  = "pending"
	statusRunning  = "running"
	statusDone     = "done"
	// batchSize 是每批处理的记录数。
	batchSize = 500
)

// MaintenanceState 是图片路径规整任务状态。
type MaintenanceState struct {
	Phase            string
	Status           string
	CursorID         int64
	ScannedRecords   int
	ConvertedRecords int
}

// stats 是写进 stats_json 的统计信息。
type stats struct {
	Scanned   int `json:"scanned"`
	Converted int `json:"converted"`
}

// imageDir 返回图片目录（与 imagesystem.imageDir 保持一致）。
func imageDir() string { return filepath.Join(paths.Data(), "images") }

// canonicalPath 把旧路径规整到当前图片目录。
//
// 目录已经正确时原样返回；路径为空或没有有效文件名时也原样返回
// （那不是「格式旧」，而是「没有路径」，不该被瞎改）。
func canonicalPath(old string) string {
	if old == "" {
		return old
	}
	base := filepath.Base(old)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return old
	}
	return filepath.Join(imageDir(), base)
}

// GetState 读取任务状态。
func GetState(ctx context.Context) (*MaintenanceState, error) {
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	var task db.OneTimeMaintenanceTask
	result := gdb.WithContext(ctx).Where("task_name = ?", taskName).First(&task)
	if result.Error != nil {
		if db.IsNotFound(result.Error) {
			// 还没有任务记录 = **还没开始**，不是「已完成」。
			// 早先这里返回 phaseDone，导致 RunIfNeeded 每次都直接返回，
			// 规整逻辑一次都不会执行。
			return &MaintenanceState{Phase: phaseNormalize, Status: statusPending}, nil
		}
		return nil, result.Error
	}
	state := &MaintenanceState{
		Phase:    task.Phase,
		Status:   task.Status,
		CursorID: task.CursorID,
	}
	// 统计信息从 stats_json 里读回来（此前这两个字段永远是 0）。
	if task.StatsJSON != "" {
		var s stats
		if err := json.Unmarshal([]byte(task.StatsJSON), &s); err == nil {
			state.ScannedRecords = s.Scanned
			state.ConvertedRecords = s.Converted
		}
	}
	return state, nil
}

// RunIfNeeded 执行一次性路径规整。
//
// 任务已标记完成时直接返回；否则按批扫描 images 表，
// 把 full_path 规整到当前图片目录，最后把任务标记为完成并记录统计。
func RunIfNeeded(ctx context.Context) error {
	state, err := GetState(ctx)
	if err != nil {
		return err
	}
	if state.Phase == phaseDone {
		return nil
	}
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	log.Info("开始图片存储路径规整")

	cursor := state.CursorID
	total := stats{Scanned: state.ScannedRecords, Converted: state.ConvertedRecords}
	for {
		var images []db.Image
		if err := gdb.WithContext(ctx).
			Where("id > ? AND full_path <> ''", cursor).
			Order("id asc").
			Limit(batchSize).
			Find(&images).Error; err != nil {
			return fmt.Errorf("扫描图片记录失败: %w", err)
		}
		if len(images) == 0 {
			break
		}
		for _, img := range images {
			cursor = int64(img.ID)
			total.Scanned++
			canonical := canonicalPath(img.FullPath)
			if canonical == img.FullPath {
				continue
			}
			if err := gdb.WithContext(ctx).Model(&img).Update("full_path", canonical).Error; err != nil {
				return fmt.Errorf("更新图片路径失败 (id=%d): %w", img.ID, err)
			}
			total.Converted++
		}
		// 每批结束落一次游标与统计，中途失败也能从断点继续。
		if err := saveProgress(ctx, gdb, cursor, total, statusRunning); err != nil {
			return err
		}
		if len(images) < batchSize {
			break
		}
	}

	if err := saveProgress(ctx, gdb, cursor, total, statusDone); err != nil {
		return err
	}
	log.Infof("图片存储路径规整完成：扫描 %d 条，改写 %d 条", total.Scanned, total.Converted)
	return nil
}

// saveProgress 保存任务游标与统计。
//
// 任务行不存在就建，存在就更新 —— 与其它一次性任务的状态机一致。
func saveProgress(ctx context.Context, gdb *gorm.DB, cursor int64, s stats, status string) error {
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("序列化规整统计失败: %w", err)
	}
	now := time.Now()
	phase := phaseNormalize
	if status == statusDone {
		phase = phaseDone
	}
	var task db.OneTimeMaintenanceTask
	result := gdb.WithContext(ctx).Where("task_name = ?", taskName).First(&task)
	if result.Error != nil {
		if !db.IsNotFound(result.Error) {
			return fmt.Errorf("读取维护任务失败: %w", result.Error)
		}
		task = db.OneTimeMaintenanceTask{
			TaskName:  taskName,
			Phase:     phase,
			Status:    status,
			StatsJSON: string(data),
			UpdatedAt: now,
		}
		if status == statusDone {
			task.CompletedAt = &now
		}
		return gdb.WithContext(ctx).Create(&task).Error
	}
	task.Phase = phase
	task.Status = status
	task.CursorID = cursor
	task.StatsJSON = string(data)
	task.UpdatedAt = now
	if status == statusDone {
		task.CompletedAt = &now
	} else {
		task.CompletedAt = nil
	}
	return gdb.WithContext(ctx).Save(&task).Error
}
