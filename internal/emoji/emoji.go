// Package emoji 提供表情包管理：哈希、注册、按描述选择、缓存清理。
//
// 对应 Python 版 src/emoji_system/*：
//   - emoji_manager.py   表情包管理器
//   - emoji_cache_cleanup.py  缓存清理
//   - maisaka_tool.py    Maisaka 表情工具
package emoji

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"gorm.io/gorm"
)

// 日志器。
var log = logger.Get("emoji")

// MaxEmojiForPrompt 是表情替换 prompt 中的最大表情数。
const MaxEmojiForPrompt = 20

// defaultMaxEmojiSizeMB 是配置缺失时使用的表情包大小兜底上限（MB）。
//
// 之前 cfg 为 nil 时完全没有大小限制，恶意或异常的大图会把整个字节切片
// 写进内存与磁盘，属于无界增长风险。
const defaultMaxEmojiSizeMB = 10

// ErrEmojiNotFound 表示按描述没有匹配到任何表情包。
var ErrEmojiNotFound = errors.New("未找到匹配的表情包")

// EmojiRecord 是内存中的表情包记录，对应 Python 版 MaiEmoji。
type EmojiRecord struct {
	FileHash     string
	FileName     string
	FullPath     string
	Description  string
	QueryCount   int
	RegisterTime *time.Time
	LastUsedTime *time.Time
}

// Manager 是表情包管理器，对应 Python 版 EmojiManager。
type Manager struct {
	mu      sync.RWMutex
	emojis  []*EmojiRecord
	cfg     *config.EmojiConfig
	dataDir string
}

// NewManager 创建表情包管理器。
func NewManager(cfg *config.EmojiConfig, dataDir string) *Manager {
	m := &Manager{cfg: cfg, dataDir: dataDir}
	// 目录创建失败不再被静默忽略：既记录日志，也保留错误供后续操作返回。
	if err := m.ensureDir(); err != nil {
		log.Warnf("创建表情包目录失败: %v", err)
	}
	return m
}

// emojiDir 返回表情包存储目录。
func (m *Manager) emojiDir() string {
	return filepath.Join(m.dataDir, "emoji")
}

// ensureDir 确保表情包目录存在。
func (m *Manager) ensureDir() error {
	if err := os.MkdirAll(m.emojiDir(), 0o755); err != nil {
		return fmt.Errorf("创建表情包目录失败: %w", err)
	}
	return nil
}

// EnsureDir 确保表情包目录存在并返回错误，供调用方显式检查。
func (m *Manager) EnsureDir() error {
	return m.ensureDir()
}

// LoadFromDB 从数据库加载已注册表情包，对应 Python 版 load_emojis_from_db。
func (m *Manager) LoadFromDB(ctx context.Context) error {
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	var records []db.Image
	if err := gdb.WithContext(ctx).
		Where("image_type = ? AND is_registered = ? AND is_banned = ?", db.ImageEmoji, true, false).
		Find(&records).Error; err != nil {
		return fmt.Errorf("加载表情包失败: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.emojis = nil
	for _, record := range records {
		if record.NoFileFlag {
			continue
		}
		emoji := &EmojiRecord{
			FileHash:     record.ImageHash,
			FullPath:     record.FullPath,
			Description:  record.Description,
			QueryCount:   record.QueryCount,
			RegisterTime: record.RegisterTime,
			LastUsedTime: record.LastUsedTime,
		}
		m.emojis = append(m.emojis, emoji)
	}
	log.Infof("已加载 %d 个表情包", len(m.emojis))
	return nil
}

// GetByHash 按 hash 获取表情包，对应 Python 版 get_emoji_by_hash。
//
// 返回的是记录副本，调用方修改不会污染管理器内部状态（否则会产生数据竞争）。
func (m *Manager) GetByHash(hash string) *EmojiRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, e := range m.emojis {
		if e.FileHash == hash {
			cp := *e
			return &cp
		}
	}
	return nil
}

// HashBytes 计算表情包哈希。
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// EnsureSaved 先缓存表情包文件与数据库记录，对应 Python 版 ensure_emoji_saved。
func (m *Manager) EnsureSaved(ctx context.Context, data []byte) (*EmojiRecord, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("表情包内容为空")
	}
	hash := HashBytes(data)
	// 检查大小限制：cfg 缺失时使用兜底上限，避免无限制写入超大图片。
	maxBytes := int64(defaultMaxEmojiSizeMB * 1024 * 1024)
	if m.cfg != nil {
		if m.cfg.MaxEmojiSizeMB > 0 {
			maxBytes = int64(m.cfg.MaxEmojiSizeMB * 1024 * 1024)
		} else {
			// 显式配置为 0 表示不限制。
			maxBytes = 0
		}
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("表情包大小超过收集上限 %g MB", float64(maxBytes)/(1024*1024))
	}
	gdb, err := db.Get()
	if err != nil {
		return nil, fmt.Errorf("获取数据库连接失败: %w", err)
	}
	// 检查是否已存在。
	var existing db.Image
	result := gdb.WithContext(ctx).Where("image_hash = ? AND image_type = ?", hash, db.ImageEmoji).First(&existing)
	if result.Error == nil {
		// 已存在。
		return &EmojiRecord{
			FileHash:    existing.ImageHash,
			FullPath:    existing.FullPath,
			Description: existing.Description,
		}, nil
	}
	if !db.IsNotFound(result.Error) {
		// 查询失败不能当成"不存在"，否则会写入重复文件与重复记录。
		return nil, fmt.Errorf("查询表情包记录失败: %w", result.Error)
	}
	// 写入文件。
	if err := m.ensureDir(); err != nil {
		return nil, err
	}
	tmpPath := filepath.Join(m.emojiDir(), hash+".tmp")
	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		return nil, fmt.Errorf("写入表情包文件失败: %w", err)
	}
	// 写入数据库。
	record := db.Image{
		ImageHash:    hash,
		FullPath:     tmpPath,
		ImageType:    db.ImageEmoji,
		IsRegistered: false,
		IsBanned:     false,
		NoFileFlag:   false,
		RecordTime:   time.Now(),
	}
	if err := gdb.WithContext(ctx).Create(&record).Error; err != nil {
		// 落库失败时删除刚写入的文件，避免留下永远无人引用的孤儿文件。
		if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
			log.Warnf("清理孤儿表情包文件失败 %s: %v", tmpPath, rmErr)
		}
		return nil, fmt.Errorf("写入表情包记录失败: %w", err)
	}
	return &EmojiRecord{FileHash: hash, FullPath: tmpPath}, nil
}

// Register 注册表情包到数据库，对应 Python 版 register_emoji_to_db。
func (m *Manager) Register(ctx context.Context, emoji *EmojiRecord) (string, error) {
	if emoji == nil {
		return "failed", fmt.Errorf("表情包记录不能为空")
	}
	gdb, err := db.Get()
	if err != nil {
		return "failed", fmt.Errorf("获取数据库连接失败: %w", err)
	}
	var existing db.Image
	result := gdb.WithContext(ctx).Where("image_hash = ? AND image_type = ?", emoji.FileHash, db.ImageEmoji).First(&existing)
	if result.Error == nil {
		if existing.IsBanned {
			return "skipped", nil
		}
		if existing.IsRegistered {
			return "skipped", nil
		}
		existing.FullPath = emoji.FullPath
		existing.Description = emoji.Description
		existing.IsRegistered = true
		existing.NoFileFlag = false
		now := time.Now()
		existing.RegisterTime = &now
		// 保存失败必须返回错误，否则内存状态与数据库会不一致。
		if err := gdb.WithContext(ctx).Save(&existing).Error; err != nil {
			return "failed", fmt.Errorf("更新表情包记录失败: %w", err)
		}
		m.upsertMemory(emoji)
		return "registered", nil
	}
	if !db.IsNotFound(result.Error) {
		return "failed", fmt.Errorf("查询表情包记录失败: %w", result.Error)
	}
	// 创建新记录。
	now := time.Now()
	record := db.Image{
		ImageHash:    emoji.FileHash,
		FullPath:     emoji.FullPath,
		Description:  emoji.Description,
		ImageType:    db.ImageEmoji,
		IsRegistered: true,
		IsBanned:     false,
		NoFileFlag:   false,
		RecordTime:   now,
		RegisterTime: &now,
	}
	if err := gdb.WithContext(ctx).Create(&record).Error; err != nil {
		return "failed", fmt.Errorf("写入表情包记录失败: %w", err)
	}
	m.upsertMemory(emoji)
	return "registered", nil
}

// upsertMemory 把表情包写入内存索引，同 hash 时覆盖而不是重复追加。
func (m *Manager) upsertMemory(rec *EmojiRecord) {
	cp := *rec
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, e := range m.emojis {
		if e.FileHash == cp.FileHash {
			m.emojis[i] = &cp
			return
		}
	}
	m.emojis = append(m.emojis, &cp)
}

// UpdateUsage 更新使用次数，对应 Python 版 update_emoji_usage_by_hash。
func (m *Manager) UpdateUsage(ctx context.Context, hash string) bool {
	gdb, err := db.Get()
	if err != nil {
		return false
	}
	now := time.Now()
	result := gdb.WithContext(ctx).Model(&db.Image{}).
		Where("image_hash = ? AND image_type = ?", hash, db.ImageEmoji).
		// 计数自增必须使用 SQL 表达式，Raw 返回的是 *gorm.DB，无法作为列值使用。
		Updates(map[string]any{"query_count": gorm.Expr("query_count + 1"), "last_used_time": now})
	if result.Error != nil || result.RowsAffected == 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.emojis {
		if e.FileHash == hash {
			e.QueryCount++
			e.LastUsedTime = &now
			break
		}
	}
	return true
}

// SelectByDescription 按描述选择表情包，对应 Python 版 get_emoji_for_emotion。
// 使用基于编辑距离的相似度打分。
//
// 未找到时返回 nil；需要区分"没找到"与"调用出错"的场景请使用 FindByDescription。
func (m *Manager) SelectByDescription(description string) *EmojiRecord {
	return m.selectByDescription(description)
}

// FindByDescription 按描述查找表情包，未找到时返回 ErrEmojiNotFound。
func (m *Manager) FindByDescription(description string) (*EmojiRecord, error) {
	rec := m.selectByDescription(description)
	if rec == nil {
		return nil, fmt.Errorf("%w: %s", ErrEmojiNotFound, strings.TrimSpace(description))
	}
	return rec, nil
}

// selectByDescription 选择相似度最高的表情包。
func (m *Manager) selectByDescription(description string) *EmojiRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.emojis) == 0 {
		return nil
	}
	desc := strings.ToLower(strings.TrimSpace(description))
	if desc == "" {
		return nil
	}
	type scored struct {
		emoji *EmojiRecord
		score float64
	}
	var scoredList []scored
	for _, e := range m.emojis {
		emotions := NormalizeTagText(e.Description)
		if len(emotions) == 0 {
			continue
		}
		maxScore := 0.0
		for _, emotion := range emotions {
			score := emotionSimilarity(desc, strings.ToLower(strings.TrimSpace(emotion)))
			if score > maxScore {
				maxScore = score
			}
		}
		if maxScore > 0 {
			scoredList = append(scoredList, scored{e, maxScore})
		}
	}
	if len(scoredList) == 0 {
		return nil
	}
	// 按 score 降序排序；同分时按 hash 升序，保证结果稳定可复现。
	sort.SliceStable(scoredList, func(i, j int) bool {
		if scoredList[i].score != scoredList[j].score {
			return scoredList[i].score > scoredList[j].score
		}
		return scoredList[i].emoji.FileHash < scoredList[j].emoji.FileHash
	})
	return scoredList[0].emoji
}

// emotionSimilarity 计算情绪标签相似度，对应 Python 版 _calculate_emotion_similarity_list。
func emotionSimilarity(s1, s2 string) float64 {
	if s1 == "" || s2 == "" {
		return 0
	}
	dist := levenshtein([]rune(s1), []rune(s2))
	maxLen := len([]rune(s1))
	if len([]rune(s2)) > maxLen {
		maxLen = len([]rune(s2))
	}
	if maxLen == 0 {
		return 0
	}
	return 1 - float64(dist)/float64(maxLen)
}

// levenshtein 计算编辑距离。
func levenshtein(r1, r2 []rune) int {
	if len(r1) < len(r2) {
		r1, r2 = r2, r1
	}
	if len(r2) == 0 {
		return len(r1)
	}
	previous := make([]int, len(r2)+1)
	for i := range previous {
		previous[i] = i
	}
	for i, c1 := range r1 {
		current := make([]int, len(r2)+1)
		current[0] = i + 1
		for j, c2 := range r2 {
			ins := previous[j+1] + 1
			del := current[j] + 1
			sub := previous[j]
			if c1 != c2 {
				sub++
			}
			current[j+1] = min3(ins, del, sub)
		}
		previous = current
	}
	return previous[len(r2)]
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}

// tagSplitPattern 匹配标签分隔符。
var tagSplitPattern = regexp.MustCompile(`[,，、;；\r\n\t]+`)

// NormalizeTagText 将文本或标签列表转为去重的情绪标签列表，对应 Python 版 _normalize_emoji_tag_text。
func NormalizeTagText(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := tagSplitPattern.Split(raw, -1)
	seen := map[string]struct{}{}
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		lower := strings.ToLower(p)
		if _, ok := seen[lower]; ok {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, p)
	}
	return out
}

// Unregister 取消注册，对应 Python 版 unregister_emoji。
func (m *Manager) Unregister(ctx context.Context, hash string) bool {
	gdb, err := db.Get()
	if err != nil {
		return false
	}
	result := gdb.WithContext(ctx).Model(&db.Image{}).
		Where("image_hash = ? AND image_type = ?", hash, db.ImageEmoji).
		Update("is_registered", false)
	if result.Error != nil {
		return false
	}
	if result.RowsAffected == 0 {
		// 记录不存在时不能报告成功。
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	filtered := m.emojis[:0]
	for _, e := range m.emojis {
		if e.FileHash != hash {
			filtered = append(filtered, e)
		}
	}
	m.emojis = filtered
	return true
}

// Ban 封禁表情包。
func (m *Manager) Ban(ctx context.Context, hash string) bool {
	gdb, err := db.Get()
	if err != nil {
		return false
	}
	result := gdb.WithContext(ctx).Model(&db.Image{}).
		Where("image_hash = ? AND image_type = ?", hash, db.ImageEmoji).
		Update("is_banned", true)
	if result.Error != nil {
		return false
	}
	if result.RowsAffected == 0 {
		// 记录不存在时不能报告成功。
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	filtered := m.emojis[:0]
	for _, e := range m.emojis {
		if e.FileHash != hash {
			filtered = append(filtered, e)
		}
	}
	m.emojis = filtered
	return true
}

// Count 返回已注册表情包数量。
func (m *Manager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.emojis)
}

// List 返回全部已注册表情包（记录副本，避免调用方改到内部状态）。
func (m *Manager) List() []*EmojiRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*EmojiRecord, 0, len(m.emojis))
	for _, e := range m.emojis {
		cp := *e
		out = append(out, &cp)
	}
	return out
}

// EmojiSelectionScore 是表情选择评分的纯函数，便于单元测试。
// 对应 Python 版 _calculate_emotion_similarity_list 中对每个表情的打分。
func EmojiSelectionScore(requestedEmotion string, emojiDescription string) float64 {
	emotions := NormalizeTagText(emojiDescription)
	if len(emotions) == 0 {
		return 0
	}
	desc := strings.ToLower(strings.TrimSpace(requestedEmotion))
	if desc == "" {
		return 0
	}
	maxScore := 0.0
	for _, emotion := range emotions {
		score := emotionSimilarity(desc, strings.ToLower(strings.TrimSpace(emotion)))
		if score > maxScore {
			maxScore = score
		}
	}
	return maxScore
}

// CleanupResult 是缓存清理结果，对应 Python 版 EmojiCacheCleanupResult。
type CleanupResult struct {
	RemovedFiles        int
	RemovedBytes        int64
	MarkedNoFileRecords int
	RemovedOrphanFiles  int
	RemovedRecords      int
}

// defaultNoFileRecordRetentionDays 是无文件记录默认保留天数。
const defaultNoFileRecordRetentionDays = 30

// RunCacheCleanup 执行一次表情包缓存清理，对应 Python 版 run_emoji_cache_cleanup。
func RunCacheCleanup(ctx context.Context, cfg config.EmojiCacheCleanupConfig, dataDir string) (*CleanupResult, error) {
	result := &CleanupResult{}
	if !cfg.Enabled {
		return result, nil
	}
	gdb, err := db.Get()
	if err != nil {
		return result, fmt.Errorf("获取数据库连接失败: %w", err)
	}
	cutoffDays := cfg.EmojiFileRetentionDays
	if cutoffDays < 1 {
		cutoffDays = 1
	}
	cutoff := time.Now().AddDate(0, 0, -cutoffDays)
	noFileRetentionDays := cfg.NoFileRecordRetentionDays
	if noFileRetentionDays < 1 {
		noFileRetentionDays = defaultNoFileRecordRetentionDays
	}
	noFileCutoff := time.Now().AddDate(0, 0, -noFileRetentionDays)

	// 读取全部表情包记录：既用于清理未注册记录，也用于判定磁盘孤儿文件。
	var records []db.Image
	if err := gdb.WithContext(ctx).Where("image_type = ?", db.ImageEmoji).Find(&records).Error; err != nil {
		return result, fmt.Errorf("查询表情包记录失败: %w", err)
	}

	var errs []error
	referenced := make(map[string]struct{}, len(records))
	for _, record := range records {
		if record.FullPath != "" {
			referenced[filepath.Clean(record.FullPath)] = struct{}{}
		}
	}

	for i := range records {
		record := records[i]
		refTime := record.LastUsedTime
		if refTime == nil {
			refTime = record.RegisterTime
		}
		if refTime == nil {
			refTime = &record.RecordTime
		}
		if record.NoFileFlag {
			// 无文件记录按配置保留期再清理一次（之前是无条件立即删除）。
			if refTime.After(noFileCutoff) {
				continue
			}
			if err := gdb.WithContext(ctx).Delete(&record).Error; err != nil {
				errs = append(errs, fmt.Errorf("删除无文件表情包记录 %s 失败: %w", record.ImageHash, err))
				continue
			}
			result.RemovedRecords++
			continue
		}
		if record.IsRegistered {
			// 已注册的记录不参与文件清理。
			continue
		}
		if refTime.After(cutoff) {
			continue
		}
		if record.FullPath != "" {
			if info, statErr := os.Stat(record.FullPath); statErr == nil {
				if rmErr := os.Remove(record.FullPath); rmErr != nil && !os.IsNotExist(rmErr) {
					errs = append(errs, fmt.Errorf("删除表情包文件 %s 失败: %w", record.FullPath, rmErr))
					continue
				}
				result.RemovedBytes += info.Size()
				result.RemovedFiles++
			} else if !os.IsNotExist(statErr) {
				errs = append(errs, fmt.Errorf("读取表情包文件 %s 失败: %w", record.FullPath, statErr))
				continue
			}
		}
		record.NoFileFlag = true
		if err := gdb.WithContext(ctx).Save(&record).Error; err != nil {
			errs = append(errs, fmt.Errorf("标记表情包记录 %s 无文件失败: %w", record.ImageHash, err))
			continue
		}
		result.MarkedNoFileRecords++
	}

	// 清理磁盘上的孤儿文件：目录中存在但数据库没有任何记录引用。
	emojiDir := filepath.Join(dataDir, "emoji")
	entries, readErr := os.ReadDir(emojiDir)
	if readErr != nil {
		if !os.IsNotExist(readErr) {
			errs = append(errs, fmt.Errorf("读取表情包目录 %s 失败: %w", emojiDir, readErr))
		}
	} else {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			fullPath := filepath.Join(emojiDir, entry.Name())
			if _, ok := referenced[filepath.Clean(fullPath)]; ok {
				continue
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				errs = append(errs, fmt.Errorf("读取表情包文件信息 %s 失败: %w", fullPath, infoErr))
				continue
			}
			if info.ModTime().After(cutoff) {
				continue
			}
			if rmErr := os.Remove(fullPath); rmErr != nil && !os.IsNotExist(rmErr) {
				errs = append(errs, fmt.Errorf("删除孤儿表情包文件 %s 失败: %w", fullPath, rmErr))
				continue
			}
			result.RemovedOrphanFiles++
			result.RemovedBytes += info.Size()
		}
	}
	return result, errors.Join(errs...)
}
