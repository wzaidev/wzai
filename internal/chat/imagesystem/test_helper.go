package imagesystem

import "github.com/maibot/maibot/internal/config"

// imageCacheCleanupConfig 构造测试用配置。
func imageCacheCleanupConfig(checkIntervalHours float64, enabled bool, fileRetention, noFileRetention int) config.ImageCacheCleanupConfig {
	return config.ImageCacheCleanupConfig{
		Enabled:                   enabled,
		CheckIntervalHours:        checkIntervalHours,
		ImageFileRetentionDays:    fileRetention,
		NoFileResultRetentionDays: noFileRetention,
	}
}
