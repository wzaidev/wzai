// Package imagesystem 移植 Python 版 src/chat/image_system/*。
//
// ImageManager 负责图片描述的生成与缓存；ImageCacheCleanup 负责周期清理。
// 本包只依赖冻结的基础包（db/config/paths/logger）与标准库，
// VLM 调用通过 VLMClient 接口注入。
package imagesystem

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
)

// VLMClient 是视觉模型调用抽象。
//
// 对应 Python：LLMServiceClient(task_name="vlm", request_type="image")。
type VLMClient interface {
	// GenerateImageDescription 根据图片字节与格式生成描述。
	GenerateImageDescription(ctx context.Context, imageBase64, imageFormat, prompt string) (string, error)
}

// VLMConfigProvider 返回当前是否配置了 VLM 模型。
type VLMConfigProvider interface {
	IsVLMTaskConfigured() bool
}

// ImageManager 是图片描述管理器。
//
// 对应 Python：src/chat/image_system/image_manager.py 的 ImageManager。
type ImageManager struct {
	mu                      sync.Mutex
	pendingDescriptionTasks map[string]context.CancelFunc
	vlm                     VLMClient
	vlmConfig               VLMConfigProvider
	promptTemplate          string
	log                     *logger.Logger
}

// NewImageManager 创建图片管理器。
//
// promptTemplate 对应 Python prompt_manager.get_prompt("image_description")。
func NewImageManager(vlm VLMClient, vlmConfig VLMConfigProvider, promptTemplate string) *ImageManager {
	ensureImageDir()
	m := &ImageManager{
		pendingDescriptionTasks: make(map[string]context.CancelFunc),
		vlm:                     vlm,
		vlmConfig:               vlmConfig,
		promptTemplate:          promptTemplate,
		log:                     logger.Get("image"),
	}
	m.cleanupLegacyImageRegistrationRecords(context.Background())
	m.log.Info("图片管理器初始化完成")
	return m
}

// Shutdown 等待描述构建任务完成。
//
// 对应 Python：ImageManager.shutdown。
func (m *ImageManager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.pendingDescriptionTasks))
	for _, cancel := range m.pendingDescriptionTasks {
		cancels = append(cancels, cancel)
	}
	m.pendingDescriptionTasks = make(map[string]context.CancelFunc)
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// GetCachedImageDescription 读取已完成的 VLM 描述，不触发新的模型调用。
//
// 对应 Python：get_cached_image_description。
func (m *ImageManager) GetCachedImageDescription(ctx context.Context, imageHash string) string {
	hashStr := hashNormalize(imageHash)
	if hashStr == "" {
		return ""
	}
	gdb, err := db.Get()
	if err != nil {
		m.log.Errorf("获取数据库连接失败: %v", err)
		return ""
	}
	var record db.Image
	findErr := gdb.WithContext(ctx).
		Where("image_hash = ? AND image_type = ?", hashStr, db.ImageImage).
		Limit(1).First(&record).Error
	if db.IsNotFound(findErr) {
		return ""
	}
	if findErr != nil {
		m.log.Errorf("查询图片记录失败: %v", findErr)
		return ""
	}
	if !record.VLMProcessed {
		return ""
	}
	return trimSpaces(record.Description)
}

// GetImageDescription 获取图片描述的封装方法。
//
// 对应 Python：get_image_description。
func (m *ImageManager) GetImageDescription(ctx context.Context, imageHash string, imageBytes []byte, waitForBuild bool) (string, error) {
	hashStr := hashNormalize(imageHash)
	if hashStr == "" {
		if len(imageBytes) == 0 {
			return "", fmt.Errorf("必须提供图片哈希值或图片字节数据")
		}
		hashStr = sha256Hex(imageBytes)
	}

	// 描述可以比缓存文件保留更久，命中描述不能跳过文件恢复。
	if len(imageBytes) > 0 {
		if _, err := m.EnsureImageSaved(ctx, imageBytes); err != nil {
			return "", fmt.Errorf("保存图片失败: %w", err)
		}
	}

	if desc := m.GetCachedImageDescription(ctx, hashStr); desc != "" {
		return desc, nil
	}

	if len(imageBytes) == 0 {
		m.log.Warnf("图片哈希值未找到，且未提供图片字节数据，返回无描述: %s", hashStr)
		return "", nil
	}

	if m.vlmConfig != nil && !m.vlmConfig.IsVLMTaskConfigured() {
		m.log.Info("未配置 VLM 模型，跳过图片识别")
		return "", nil
	}

	if !waitForBuild {
		m.scheduleDescriptionBuild(ctx, hashStr, imageBytes)
		return "", nil
	}

	m.log.Infof("图片描述未找到，哈希值: %s，准备生成新描述", hashStr)
	image, err := m.BuildImageDescription(ctx, imageBytes, nil)
	if err != nil {
		m.log.Errorf("生成图片描述时发生错误: %v", err)
		return "", nil
	}
	return image.Description, nil
}

// EnsureImageSaved 先保存图片记录，确保后续可以按哈希回填图片内容。
//
// 对应 Python：ensure_image_saved。
func (m *ImageManager) EnsureImageSaved(ctx context.Context, imageBytes []byte) (*MaiImage, error) {
	if len(imageBytes) == 0 {
		return nil, fmt.Errorf("图片字节数据为空")
	}
	hashStr := sha256Hex(imageBytes)
	gdb, err := db.Get()
	if err != nil {
		return nil, fmt.Errorf("获取数据库连接失败: %w", err)
	}

	var existing db.Image
	findErr := gdb.WithContext(ctx).
		Where("image_hash = ? AND image_type = ?", hashStr, db.ImageImage).
		Limit(1).First(&existing).Error
	if findErr == nil {
		m.normalizeImageRegistrationFields(&existing)
		if !existing.NoFileFlag && fileExists(existing.FullPath) {
			now := time.Now()
			existing.LastUsedTime = &now
			existing.QueryCount++
			gdb.WithContext(ctx).Model(&db.Image{}).Where("id = ?", existing.ID).
				Updates(map[string]any{"last_used_time": now, "query_count": existing.QueryCount})
			return dbImageToMai(&existing, imageBytes), nil
		}
		m.log.Infof("图片记录存在但文件缺失，准备重新保存图片文件，哈希值: %s", hashStr)
	} else if !db.IsNotFound(findErr) {
		return nil, fmt.Errorf("查询图片记录失败: %w", findErr)
	}

	imageFormat := detectImageFormat(imageBytes)
	fullPath := imagePath(hashStr, imageFormat)
	if err := os.WriteFile(fullPath, imageBytes, 0o644); err != nil {
		return nil, fmt.Errorf("写入图片文件失败: %w", err)
	}

	if !m.upsertSavedImageRecord(ctx, hashStr, fullPath, imageFormat) {
		return nil, fmt.Errorf("保存图片记录到数据库失败: %s", hashStr)
	}
	// 缓存条目数上限：超出时按最旧优先淘汰，避免磁盘被图片无限占满。
	if _, err := EnforceImageCacheLimit(ctx, MaxCachedImages); err != nil {
		m.log.Warnf("执行图片缓存上限淘汰失败: %v", err)
	}
	return &MaiImage{FileHash: hashStr, FullPath: fullPath, ImageFormat: imageFormat, ImageBytes: imageBytes}, nil
}

// upsertSavedImageRecord 保存图片记录，或在文件被清理后恢复同 hash 记录的文件状态。
//
// 对应 Python：_upsert_saved_image_record。
func (m *ImageManager) upsertSavedImageRecord(ctx context.Context, hashStr, fullPath, imageFormat string) bool {
	gdb, err := db.Get()
	if err != nil {
		m.log.Errorf("获取数据库连接失败: %v", err)
		return false
	}
	now := time.Now()
	var existing db.Image
	findErr := gdb.WithContext(ctx).
		Where("image_hash = ? AND image_type = ?", hashStr, db.ImageImage).
		Limit(1).First(&existing).Error
	if db.IsNotFound(findErr) {
		record := db.Image{
			ImageHash:    hashStr,
			FullPath:     fullPath,
			ImageType:    db.ImageImage,
			QueryCount:   0,
			IsRegistered: false,
			NoFileFlag:   false,
			RecordTime:   now,
			LastUsedTime: &now,
		}
		if err := gdb.WithContext(ctx).Create(&record).Error; err != nil {
			m.log.Errorf("创建图片记录失败: %v", err)
			return false
		}
		return true
	}
	if findErr != nil {
		m.log.Errorf("查询图片记录失败: %v", findErr)
		return false
	}
	m.normalizeImageRegistrationFields(&existing)
	existing.FullPath = fullPath
	existing.NoFileFlag = false
	existing.LastUsedTime = &now
	if err := gdb.WithContext(ctx).Model(&db.Image{}).Where("id = ?", existing.ID).
		Updates(map[string]any{
			"full_path":      fullPath,
			"no_file_flag":   false,
			"last_used_time": now,
			"is_registered":  false,
			"register_time":  nil,
		}).Error; err != nil {
		m.log.Errorf("更新图片记录失败: %v", err)
		return false
	}
	return true
}

// BuildImageDescription 在图片已保存的前提下生成或补齐图片描述。
//
// 对应 Python：build_image_description。
func (m *ImageManager) BuildImageDescription(ctx context.Context, imageBytes []byte, savedImage *MaiImage) (*MaiImage, error) {
	maiImage := savedImage
	if maiImage == nil {
		saved, err := m.EnsureImageSaved(ctx, imageBytes)
		if err != nil {
			return nil, err
		}
		maiImage = saved
	}
	if maiImage.ImageFormat == "" {
		maiImage.ImageFormat = detectImageFormat(imageBytes)
	}
	if maiImage.VLMProcessed && maiImage.Description != "" {
		return maiImage, nil
	}
	if m.vlmConfig != nil && !m.vlmConfig.IsVLMTaskConfigured() {
		m.log.Infof("未配置 VLM 模型，跳过图片识别: %s", maiImage.FileHash)
		return maiImage, nil
	}
	if m.vlm == nil {
		return maiImage, nil
	}

	desc, err := m.generateImageDescription(ctx, imageBytes, maiImage.ImageFormat)
	if err != nil {
		return nil, fmt.Errorf("生成图片描述失败: %w", err)
	}
	maiImage.Description = desc
	maiImage.VLMProcessed = true
	if !m.UpdateImageDescription(ctx, maiImage) {
		return nil, fmt.Errorf("更新图片描述失败: %s", maiImage.FileHash)
	}
	return maiImage, nil
}

// generateImageDescription 调用 VLM 生成描述。
//
// 对应 Python：_generate_image_description。
func (m *ImageManager) generateImageDescription(ctx context.Context, imageBytes []byte, imageFormat string) (string, error) {
	prompt := m.promptTemplate
	if prompt == "" {
		prompt = "请描述这张图片的内容。"
	}
	imageBase64 := base64.StdEncoding.EncodeToString(imageBytes)
	desc, err := m.vlm.GenerateImageDescription(ctx, imageBase64, imageFormat, prompt)
	if err != nil {
		return "", err
	}
	if desc == "" {
		m.log.Warn("VLM未能生成图片描述")
	}
	return desc, nil
}

// UpdateImageDescription 更新图片描述。
//
// 对应 Python：update_image_description。
func (m *ImageManager) UpdateImageDescription(ctx context.Context, image *MaiImage) bool {
	gdb, err := db.Get()
	if err != nil {
		m.log.Errorf("获取数据库连接失败: %v", err)
		return false
	}
	var record db.Image
	findErr := gdb.WithContext(ctx).
		Where("image_hash = ? AND image_type = ?", image.FileHash, db.ImageImage).
		Limit(1).First(&record).Error
	if db.IsNotFound(findErr) {
		m.log.Errorf("未找到哈希值为 %s 的图片记录，无法更新描述", image.FileHash)
		return false
	}
	if findErr != nil {
		m.log.Errorf("查询图片记录失败: %v", findErr)
		return false
	}
	m.normalizeImageRegistrationFields(&record)
	now := time.Now()
	if err := gdb.WithContext(ctx).Model(&db.Image{}).Where("id = ?", record.ID).
		Updates(map[string]any{
			"description":    image.Description,
			"vlm_processed":  image.VLMProcessed,
			"last_used_time": now,
		}).Error; err != nil {
		m.log.Errorf("更新图片描述失败: %v", err)
		return false
	}
	m.log.Infof("理解图片: %s", image.Description)
	return true
}

// RegisterImageToDB 将图片对象注册到数据库中。
//
// 对应 Python：register_image_to_db。
func (m *ImageManager) RegisterImageToDB(ctx context.Context, image *MaiImage) bool {
	if image == nil || image.FullPath == "" || !fileExists(image.FullPath) {
		m.log.Error("无效的图片对象或图片文件不存在，无法注册到数据库")
		return false
	}
	gdb, err := db.Get()
	if err != nil {
		m.log.Errorf("获取数据库连接失败: %v", err)
		return false
	}
	now := time.Now()
	record := db.Image{
		ImageHash:    image.FileHash,
		FullPath:     image.FullPath,
		ImageType:    db.ImageImage,
		IsRegistered: false,
		NoFileFlag:   false,
		RecordTime:   now,
		LastUsedTime: &now,
		Description:  image.Description,
		VLMProcessed: image.VLMProcessed,
	}
	if err := gdb.WithContext(ctx).Create(&record).Error; err != nil {
		m.log.Errorf("保存图片记录到数据库时发生错误: %v", err)
		return false
	}
	return true
}

// DeleteImage 删除图片记录和对应的文件。
//
// 对应 Python：delete_image。
func (m *ImageManager) DeleteImage(ctx context.Context, image *MaiImage) bool {
	gdb, err := db.Get()
	if err != nil {
		m.log.Errorf("获取数据库连接失败: %v", err)
		return false
	}
	result := gdb.WithContext(ctx).
		Where("image_hash = ? AND image_type = ?", image.FileHash, db.ImageImage).
		Delete(&db.Image{})
	if result.Error != nil {
		m.log.Errorf("删除图片记录失败: %v", result.Error)
		return false
	}
	if result.RowsAffected == 0 {
		m.log.Errorf("未找到哈希值为 %s 的图片记录，无法删除", image.FileHash)
		return false
	}
	m.log.Infof("成功删除图片记录: %s", image.FileHash)
	if image.FullPath != "" && fileExists(image.FullPath) {
		if err := os.Remove(image.FullPath); err != nil {
			m.log.Warnf("删除图片文件失败: %v", err)
		}
	}
	return true
}

// GetImageFromDB 从数据库中根据图片哈希值获取图片记录。
//
// 对应 Python：get_image_from_db。
func (m *ImageManager) GetImageFromDB(ctx context.Context, imageHash string) *MaiImage {
	gdb, err := db.Get()
	if err != nil {
		m.log.Errorf("获取数据库连接失败: %v", err)
		return nil
	}
	var record db.Image
	findErr := gdb.WithContext(ctx).
		Where("image_hash = ? AND image_type = ?", imageHash, db.ImageImage).
		Limit(1).First(&record).Error
	if db.IsNotFound(findErr) {
		m.log.Infof("未找到哈希值为 %s 的图片记录", imageHash)
		return nil
	}
	if findErr != nil {
		m.log.Errorf("查询图片记录失败: %v", findErr)
		return nil
	}
	if record.NoFileFlag {
		m.log.Warnf("数据库记录标记为文件不存在，哈希值: %s", imageHash)
		return nil
	}
	return dbImageToMai(&record, nil)
}

// CleanupInvalidDescriptionsInDB 清理数据库中无效的图片记录。
//
// 对应 Python：cleanup_invalid_descriptions_in_db。
func (m *ImageManager) CleanupInvalidDescriptionsInDB(ctx context.Context) (int, int) {
	gdb, err := db.Get()
	if err != nil {
		m.log.Errorf("获取数据库连接失败: %v", err)
		return 0, 0
	}
	var records []db.Image
	if err := gdb.WithContext(ctx).Where("image_type = ?", db.ImageImage).Find(&records).Error; err != nil {
		m.log.Errorf("查询图片记录失败: %v", err)
		return 0, 0
	}
	invalidCounter := 0
	nullPathCounter := 0
	for _, record := range records {
		if trimSpaces(record.Description) == "" {
			if record.FullPath != "" && fileExists(record.FullPath) {
				_ = os.Remove(record.FullPath)
			}
			gdb.WithContext(ctx).Delete(&db.Image{}, record.ID)
			invalidCounter++
		} else if record.FullPath != "" && !fileExists(record.FullPath) {
			gdb.WithContext(ctx).Delete(&db.Image{}, record.ID)
			nullPathCounter++
		}
	}
	m.log.Infof("清理完成: %d 条无效描述记录，%d 条文件路径不存在记录", invalidCounter, nullPathCounter)
	return invalidCounter, nullPathCounter
}

// cleanupLegacyImageRegistrationRecords 清理误标记的注册字段。
//
// 对应 Python：cleanup_legacy_image_registration_records。
func (m *ImageManager) cleanupLegacyImageRegistrationRecords(ctx context.Context) {
	gdb, err := db.Get()
	if err != nil {
		m.log.Errorf("获取数据库连接失败: %v", err)
		return
	}
	var records []db.Image
	if err := gdb.WithContext(ctx).Where("image_type = ?", db.ImageImage).Find(&records).Error; err != nil {
		m.log.Errorf("查询图片记录失败: %v", err)
		return
	}
	fixed := 0
	for _, record := range records {
		if !m.normalizeImageRegistrationFields(&record) {
			continue
		}
		gdb.WithContext(ctx).Model(&db.Image{}).Where("id = ?", record.ID).
			Updates(map[string]any{"is_registered": false, "register_time": nil})
		fixed++
	}
	if fixed > 0 {
		m.log.Infof("Cleaned mistaken registration state on %d image records", fixed)
	}
}

// normalizeImageRegistrationFields 修正误标记为已注册的图片记录。
//
// 对应 Python：_normalize_image_registration_fields。
func (m *ImageManager) normalizeImageRegistrationFields(record *db.Image) bool {
	if record.ImageType != db.ImageImage {
		return false
	}
	if !record.IsRegistered && record.RegisterTime == nil {
		return false
	}
	record.IsRegistered = false
	record.RegisterTime = nil
	return true
}

// scheduleDescriptionBuild 调度图片描述后台构建任务。
//
// 对应 Python：_schedule_description_build。
func (m *ImageManager) scheduleDescriptionBuild(parentCtx context.Context, imageHash string, imageBytes []byte) {
	if m.vlmConfig != nil && !m.vlmConfig.IsVLMTaskConfigured() {
		m.log.Info("未配置 VLM 模型，跳过图片后台识别任务")
		return
	}
	m.mu.Lock()
	if _, exists := m.pendingDescriptionTasks[imageHash]; exists {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parentCtx)
	m.pendingDescriptionTasks[imageHash] = cancel
	m.mu.Unlock()

	go func() {
		defer func() {
			// 兜底：goroutine 里未捕获的 panic 会**直接终止整个进程**。
			// 这里做的是图片解析 + VLM 调用，第三方图像库或异常输入都可能 panic，
			// 不能让一张坏图片把 bot 带走。
			if r := recover(); r != nil {
				m.log.Errorf("图片描述后台构建 panic，哈希值: %s，错误: %v", imageHash, r)
			}
			m.mu.Lock()
			if cancel, ok := m.pendingDescriptionTasks[imageHash]; ok {
				cancel()
				delete(m.pendingDescriptionTasks, imageHash)
			}
			m.mu.Unlock()
		}()
		m.log.Debugf("图片描述后台构建已开始，哈希值: %s", imageHash)
		if _, err := m.BuildImageDescription(ctx, imageBytes, nil); err != nil {
			m.log.Warnf("图片描述后台构建失败，哈希值: %s，错误: %v", imageHash, err)
			return
		}
		m.log.Debugf("图片描述后台构建完成，哈希值: %s", imageHash)
	}()
}

// MaiImage 是图片数据模型。
//
// 对应 Python：src/common/data_models/image_data_model.py 的 MaiImage。
type MaiImage struct {
	FileHash     string
	FullPath     string
	ImageFormat  string
	ImageBytes   []byte
	Description  string
	VLMProcessed bool
}

func dbImageToMai(record *db.Image, imageBytes []byte) *MaiImage {
	return &MaiImage{
		FileHash:     record.ImageHash,
		FullPath:     record.FullPath,
		ImageFormat:  detectImageFormat(nil),
		ImageBytes:   imageBytes,
		Description:  record.Description,
		VLMProcessed: record.VLMProcessed,
	}
}

func ensureImageDir() {
	_ = paths.EnsureDir(imageDir())
}

func imageDir() string { return filepath.Join(paths.Data(), "images") }

func imagePath(hashStr, imageFormat string) string {
	ext := imageFormat
	if ext == "" {
		ext = "png"
	}
	return filepath.Join(imageDir(), hashStr+"."+ext)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hashNormalize(hash string) string { return trimSpaces(hash) }

func trimSpaces(s string) string {
	if s == "" {
		return s
	}
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// detectImageFormat 根据魔数识别图片格式。
//
// Python 版由 MaiImage.calculate_hash_format 实现，依赖 PIL；
// Go 版只读头部字节即可判断。
func detectImageFormat(data []byte) string {
	if len(data) < 4 {
		return "png"
	}
	switch {
	case data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4E && data[3] == 0x47:
		return "png"
	case data[0] == 0xFF && data[1] == 0xD8:
		return "jpg"
	case data[0] == 0x47 && data[1] == 0x49 && data[2] == 0x46:
		return "gif"
	case len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "webp"
	case len(data) >= 2 && data[0] == 0x42 && data[1] == 0x4D:
		return "bmp"
	case len(data) >= 12 && string(data[0:4]) == "\x00\x00\x00\x0c" && string(data[4:12]) == "ftypavif":
		return "avif"
	default:
		return "png"
	}
}
