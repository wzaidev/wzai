package imagesystem

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
)

// 缓存图片扩展名与轮询参数，对应 Python image_cache_cleanup.py 的同名常量。
var cacheImageExtensions = map[string]bool{
	".avif": true, ".bmp": true, ".gif": true,
	".jpeg": true, ".jpg": true, ".png": true, ".webp": true,
}

const (
	disabledPollSeconds = 300
	cleanupBatchSize    = 1000
)

// ImageCacheCleanupResult 是一次清理的统计结果。
//
// 对应 Python：ImageCacheCleanupResult。
type ImageCacheCleanupResult struct {
	RemovedFiles             int
	RemovedBytes             int
	MarkedNoFileRecords      int
	RemovedOrphanFiles       int
	RemovedOrphanBytes       int
	RemovedRecords           int
	RestoredFileFlags        int
	SkippedOutsideCacheFiles int
}

// Changed 返回是否有任何变更。
func (r ImageCacheCleanupResult) Changed() bool {
	return r.RemovedFiles != 0 || r.RemovedBytes != 0 || r.MarkedNoFileRecords != 0 ||
		r.RemovedOrphanFiles != 0 || r.RemovedOrphanBytes != 0 || r.RemovedRecords != 0 ||
		r.RestoredFileFlags != 0
}

// RunImageCacheCleanup 执行一次图片缓存清理。
//
// 对应 Python：image_cache_cleanup.run_image_cache_cleanup。
func RunImageCacheCleanup(ctx context.Context, cfg config.ImageCacheCleanupConfig) ImageCacheCleanupResult {
	log := logger.Get("image_cache_cleanup")
	now := time.Now()
	fileRetentionDays := cfg.ImageFileRetentionDays
	if fileRetentionDays < 1 {
		fileRetentionDays = 1
	}
	fileCutoff := now.AddDate(0, 0, -fileRetentionDays)

	result := cleanupTrackedImageFiles(ctx, now, fileCutoff, cleanupBatchSize, log)
	result = mergeResults(result, cleanupOrphanImageFiles(fileCutoff, cleanupBatchSize, log))

	resultRetentionDays := cfg.NoFileResultRetentionDays
	if resultRetentionDays < 1 {
		resultRetentionDays = 1
	}
	resultCutoff := now.AddDate(0, 0, -resultRetentionDays)
	result = mergeResults(result, cleanupNoFileResults(ctx, now, resultCutoff, cleanupBatchSize, log))

	if result.Changed() || result.SkippedOutsideCacheFiles != 0 {
		log.Infof("图片缓存自动清理完成：删除文件 %d 个/%d 字节，删除孤立文件 %d 个/%d 字节，"+
			"标记无文件记录 %d 条，删除识别结果 %d 条，恢复文件状态 %d 条，跳过缓存目录外文件 %d 个",
			result.RemovedFiles, result.RemovedBytes, result.RemovedOrphanFiles, result.RemovedOrphanBytes,
			result.MarkedNoFileRecords, result.RemovedRecords, result.RestoredFileFlags,
			result.SkippedOutsideCacheFiles)
	}
	return result
}

// IntervalSeconds 返回清理轮询间隔秒数。
//
// 对应 Python：_interval_seconds。
func IntervalSeconds(cfg config.ImageCacheCleanupConfig) float64 {
	seconds := cfg.CheckIntervalHours * 3600
	if seconds < 60 {
		seconds = 60
	}
	return seconds
}

// cleanupTrackedImageFiles 清理数据库追踪的图片文件。
//
// 对应 Python：_cleanup_tracked_image_files。
func cleanupTrackedImageFiles(
	ctx context.Context,
	now, cutoff time.Time,
	batchSize int,
	log *logger.Logger,
) ImageCacheCleanupResult {
	result := ImageCacheCleanupResult{}
	gdb, err := db.Get()
	if err != nil {
		log.Errorf("获取数据库连接失败: %v", err)
		return result
	}

	var records []db.Image
	if err := gdb.WithContext(ctx).Where("image_type = ?", db.ImageImage).Find(&records).Error; err != nil {
		log.Errorf("查询图片记录失败: %v", err)
		return result
	}

	processed := 0
	for _, record := range records {
		if processed >= batchSize {
			break
		}
		cachePath := resolveCacheImagePath(record.FullPath)
		fileExists := record.FullPath != "" && fileExists(record.FullPath)

		if record.NoFileFlag {
			if fileExists {
				gdb.WithContext(ctx).Model(&db.Image{}).Where("id = ?", record.ID).
					Update("no_file_flag", false)
				result.RestoredFileFlags++
				processed++
			}
			continue
		}

		if !fileExists {
			gdb.WithContext(ctx).Model(&db.Image{}).Where("id = ?", record.ID).
				Update("no_file_flag", true)
			result.MarkedNoFileRecords++
			processed++
			continue
		}

		if recordReferenceTime(record, now).After(cutoff) {
			continue
		}
		if cachePath == "" {
			result.SkippedOutsideCacheFiles++
			continue
		}

		info, err := os.Stat(cachePath)
		if err != nil {
			log.Warnf("读取图片缓存文件失败: %s, error=%v", cachePath, err)
			continue
		}
		if err := os.Remove(cachePath); err != nil {
			log.Warnf("清理图片缓存文件失败: %s, error=%v", cachePath, err)
			continue
		}
		gdb.WithContext(ctx).Model(&db.Image{}).Where("id = ?", record.ID).
			Update("no_file_flag", true)
		result.RemovedFiles++
		result.RemovedBytes += int(info.Size())
		result.MarkedNoFileRecords++
		processed++
	}
	return result
}

// cleanupOrphanImageFiles 清理缓存目录中未被数据库追踪的孤立文件。
//
// 对应 Python：_cleanup_orphan_image_files。
func cleanupOrphanImageFiles(cutoff time.Time, batchSize int, log *logger.Logger) ImageCacheCleanupResult {
	result := ImageCacheCleanupResult{}
	imageDir := filepath.Join(paths.Data(), "images")
	info, err := os.Stat(imageDir)
	if err != nil || !info.IsDir() {
		return result
	}

	trackedPaths := getTrackedCachePaths(log)
	cutoffTimestamp := cutoff.Unix()

	err = filepath.WalkDir(imageDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if result.RemovedOrphanFiles >= batchSize {
			return filepath.SkipDir
		}
		if !cacheImageExtensions[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		absPath, err := filepath.Abs(path)
		if err != nil {
			return nil
		}
		fileInfo, err := os.Stat(path)
		if err != nil {
			log.Warnf("读取孤立图片缓存文件失败: %s, error=%v", path, err)
			return nil
		}
		if trackedPaths[absPath] || fileInfo.ModTime().Unix() > cutoffTimestamp {
			return nil
		}
		if err := os.Remove(path); err != nil {
			log.Warnf("清理孤立图片缓存文件失败: %s, error=%v", path, err)
			return nil
		}
		result.RemovedOrphanFiles++
		result.RemovedOrphanBytes += int(fileInfo.Size())
		return nil
	})
	if err != nil {
		log.Warnf("遍历图片缓存目录失败: %v", err)
	}
	return result
}

// cleanupNoFileResults 清理无文件且超期的识别结果记录。
//
// 对应 Python：_cleanup_no_file_results。
func cleanupNoFileResults(
	ctx context.Context,
	now, cutoff time.Time,
	batchSize int,
	log *logger.Logger,
) ImageCacheCleanupResult {
	result := ImageCacheCleanupResult{}
	gdb, err := db.Get()
	if err != nil {
		log.Errorf("获取数据库连接失败: %v", err)
		return result
	}

	var records []db.Image
	if err := gdb.WithContext(ctx).Where("image_type = ?", db.ImageImage).Find(&records).Error; err != nil {
		log.Errorf("查询图片记录失败: %v", err)
		return result
	}

	processed := 0
	for _, record := range records {
		if processed >= batchSize {
			break
		}
		fileExists := record.FullPath != "" && fileExists(record.FullPath)
		if fileExists {
			if record.NoFileFlag {
				gdb.WithContext(ctx).Model(&db.Image{}).Where("id = ?", record.ID).
					Update("no_file_flag", false)
				result.RestoredFileFlags++
				processed++
			}
			continue
		}
		if !record.NoFileFlag {
			gdb.WithContext(ctx).Model(&db.Image{}).Where("id = ?", record.ID).
				Update("no_file_flag", true)
			result.MarkedNoFileRecords++
			processed++
			continue
		}
		if recordReferenceTime(record, now).After(cutoff) {
			continue
		}
		gdb.WithContext(ctx).Delete(&db.Image{}, record.ID)
		result.RemovedRecords++
		processed++
	}
	return result
}

func getTrackedCachePaths(log *logger.Logger) map[string]bool {
	paths := make(map[string]bool)
	gdb, err := db.Get()
	if err != nil {
		return paths
	}
	var records []db.Image
	if err := gdb.Where("image_type = ?", db.ImageImage).Find(&records).Error; err != nil {
		return paths
	}
	for _, record := range records {
		if cachePath := resolveCacheImagePath(record.FullPath); cachePath != "" {
			if abs, err := filepath.Abs(cachePath); err == nil {
				paths[abs] = true
			}
		}
	}
	return paths
}

func resolveCacheImagePath(pathText string) string {
	if pathText == "" {
		return ""
	}
	if !fileExists(pathText) {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(pathText))
	if !cacheImageExtensions[ext] {
		return ""
	}
	imageDir := filepath.Join(paths.Data(), "images")
	absPath, err := filepath.Abs(pathText)
	if err != nil {
		return ""
	}
	absDir, err := filepath.Abs(imageDir)
	if err != nil {
		return ""
	}
	if !strings.HasPrefix(absPath, absDir) {
		return ""
	}
	return pathText
}

func recordReferenceTime(record db.Image, fallback time.Time) time.Time {
	if record.LastUsedTime != nil {
		return *record.LastUsedTime
	}
	if !record.RecordTime.IsZero() {
		return record.RecordTime
	}
	return fallback
}

func mergeResults(target, source ImageCacheCleanupResult) ImageCacheCleanupResult {
	target.RemovedFiles += source.RemovedFiles
	target.RemovedBytes += source.RemovedBytes
	target.MarkedNoFileRecords += source.MarkedNoFileRecords
	target.RemovedOrphanFiles += source.RemovedOrphanFiles
	target.RemovedOrphanBytes += source.RemovedOrphanBytes
	target.RemovedRecords += source.RemovedRecords
	target.RestoredFileFlags += source.RestoredFileFlags
	target.SkippedOutsideCacheFiles += source.SkippedOutsideCacheFiles
	return target
}
