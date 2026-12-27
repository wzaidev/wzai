package emoji

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
)

// openTestDB 打开一个仅用于当前测试的临时数据库。
//
// db 包使用全局单例，因此这里在测试结束时主动关闭，保证下一个用例能拿到干净的库。
func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dir := t.TempDir()
	gdb, err := db.OpenAt(filepath.Join(dir, db.DBFileName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
	})
	return gdb
}

// TestEnsureSavedSizeLimit 覆盖表情包大小上限。
//
// 回归点：cfg 为 nil 时旧代码完全没有上限检查，属于无界内存/磁盘增长风险。
func TestEnsureSavedSizeLimit(t *testing.T) {
	ctx := context.Background()
	openTestDB(t)

	tests := []struct {
		name      string
		cfg       *config.EmojiConfig
		dataSize  int
		wantErr   bool
		errSubstr string
	}{
		{
			name:      "空内容直接报错",
			cfg:       &config.EmojiConfig{MaxEmojiSizeMB: 1},
			dataSize:  0,
			wantErr:   true,
			errSubstr: "内容为空",
		},
		{
			name:      "超过配置上限",
			cfg:       &config.EmojiConfig{MaxEmojiSizeMB: 0.001},
			dataSize:  4096,
			wantErr:   true,
			errSubstr: "超过收集上限",
		},
		{
			name:      "cfg 为 nil 时使用兜底上限",
			cfg:       nil,
			dataSize:  11 * 1024 * 1024,
			wantErr:   true,
			errSubstr: "超过收集上限",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := NewManager(tt.cfg, t.TempDir())
			data := make([]byte, tt.dataSize)
			for i := range data {
				data[i] = byte(i)
			}
			rec, err := mgr.EnsureSaved(ctx, data)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errSubstr)
				assert.Nil(t, rec)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, rec)
		})
	}
}

// TestEnsureSavedIdempotent 覆盖重复保存只产生一条记录与一个文件。
func TestEnsureSavedIdempotent(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	dataDir := t.TempDir()
	mgr := NewManager(&config.EmojiConfig{MaxEmojiSizeMB: 5}, dataDir)
	payload := []byte("emoji-binary-content")

	first, err := mgr.EnsureSaved(ctx, payload)
	require.NoError(t, err)
	require.NotNil(t, first)

	second, err := mgr.EnsureSaved(ctx, payload)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.Equal(t, first.FullPath, second.FullPath)

	var count int64
	require.NoError(t, gdb.Model(&db.Image{}).Where("image_hash = ?", first.FileHash).Count(&count).Error)
	assert.Equal(t, int64(1), count)

	entries, err := os.ReadDir(filepath.Join(dataDir, "emoji"))
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

// TestEnsureSavedQueryErrorNotTreatedAsMissing 覆盖查询失败不能当成"记录不存在"。
//
// 回归点：旧代码只要 First 出错就继续写文件与写记录，数据库异常时会留下重复数据与孤儿文件。
func TestEnsureSavedQueryErrorNotTreatedAsMissing(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	dataDir := t.TempDir()
	mgr := NewManager(&config.EmojiConfig{MaxEmojiSizeMB: 5}, dataDir)

	// 破坏表结构，让查询以"表不存在"失败（不是 not found）。
	require.NoError(t, gdb.Exec("DROP TABLE images").Error)

	rec, err := mgr.EnsureSaved(ctx, []byte("payload"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "查询表情包记录失败")
	assert.Nil(t, rec)

	// 不允许留下孤儿文件。
	entries, readErr := os.ReadDir(filepath.Join(dataDir, "emoji"))
	require.NoError(t, readErr)
	assert.Empty(t, entries)
}

// TestRegisterNilRecord 覆盖空记录注册不再 panic。
func TestRegisterNilRecord(t *testing.T) {
	ctx := context.Background()
	openTestDB(t)

	mgr := NewManager(&config.EmojiConfig{}, t.TempDir())
	status, err := mgr.Register(ctx, nil)
	require.Error(t, err)
	assert.Equal(t, "failed", status)
	assert.Contains(t, err.Error(), "不能为空")
}

// TestRegisterDedupAndSkip 覆盖注册去重与重复注册被跳过。
func TestRegisterDedupAndSkip(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	mgr := NewManager(&config.EmojiConfig{}, t.TempDir())
	rec := &EmojiRecord{FileHash: "hash-1", FullPath: "path-1", Description: "开心"}

	status, err := mgr.Register(ctx, rec)
	require.NoError(t, err)
	assert.Equal(t, "registered", status)
	assert.Equal(t, 1, mgr.Count())

	// 重复注册：数据库已注册时应跳过，内存也不能重复。
	status, err = mgr.Register(ctx, rec)
	require.NoError(t, err)
	assert.Equal(t, "skipped", status)
	assert.Equal(t, 1, mgr.Count())

	var dbCount int64
	require.NoError(t, gdb.Model(&db.Image{}).Where("image_hash = ?", "hash-1").Count(&dbCount).Error)
	assert.Equal(t, int64(1), dbCount)
}

// TestRegisterUpdatesUnregisteredRecord 覆盖未注册记录被更新而不是追加重复项。
func TestRegisterUpdatesUnregisteredRecord(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	require.NoError(t, gdb.Create(&db.Image{
		ImageHash:    "hash-2",
		FullPath:     "old-path",
		Description:  "旧描述",
		ImageType:    db.ImageEmoji,
		IsRegistered: false,
		RecordTime:   time.Now(),
	}).Error)

	mgr := NewManager(&config.EmojiConfig{}, t.TempDir())
	status, err := mgr.Register(ctx, &EmojiRecord{FileHash: "hash-2", FullPath: "new-path", Description: "新描述"})
	require.NoError(t, err)
	assert.Equal(t, "registered", status)
	assert.Equal(t, 1, mgr.Count())

	var record db.Image
	require.NoError(t, gdb.Where("image_hash = ?", "hash-2").First(&record).Error)
	assert.True(t, record.IsRegistered)
	assert.Equal(t, "new-path", record.FullPath)
	assert.Equal(t, "新描述", record.Description)
}

// TestUpdateUsageIncrementsQueryCount 覆盖使用次数自增。
//
// 回归点：旧代码用 gdb.Raw(...) 作为列值，GORM 无法把它当作 SQL 表达式，计数永远不会增加。
func TestUpdateUsageIncrementsQueryCount(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	require.NoError(t, gdb.Create(&db.Image{
		ImageHash:    "hash-usage",
		FullPath:     "usage-path",
		ImageType:    db.ImageEmoji,
		IsRegistered: false,
		RecordTime:   time.Now(),
	}).Error)

	mgr := NewManager(&config.EmojiConfig{}, t.TempDir())
	status, err := mgr.Register(ctx, &EmojiRecord{FileHash: "hash-usage", FullPath: "usage-path"})
	require.NoError(t, err)
	require.Equal(t, "registered", status)

	ok := mgr.UpdateUsage(ctx, "hash-usage")
	assert.True(t, ok)

	var record db.Image
	require.NoError(t, gdb.Where("image_hash = ?", "hash-usage").First(&record).Error)
	assert.Equal(t, 1, record.QueryCount)
	assert.NotNil(t, record.LastUsedTime)

	// 内存索引也要同步。
	cached := mgr.GetByHash("hash-usage")
	require.NotNil(t, cached)
	assert.Equal(t, 1, cached.QueryCount)
}

// TestUnregisterAndBanMissingRecord 覆盖不存在的记录不会被报告为成功。
func TestUnregisterAndBanMissingRecord(t *testing.T) {
	ctx := context.Background()
	openTestDB(t)

	mgr := NewManager(&config.EmojiConfig{}, t.TempDir())
	assert.False(t, mgr.Unregister(ctx, "not-exist"))
	assert.False(t, mgr.Ban(ctx, "not-exist"))
}

// TestGetByHashAndListReturnCopies 覆盖读取接口返回副本。
//
// 回归点：旧实现直接返回内部指针，调用方修改会污染管理器状态并引发数据竞争。
func TestGetByHashAndListReturnCopies(t *testing.T) {
	ctx := context.Background()
	openTestDB(t)

	mgr := NewManager(&config.EmojiConfig{}, t.TempDir())
	_, err := mgr.Register(ctx, &EmojiRecord{FileHash: "hash-copy", FullPath: "p", Description: "原始描述"})
	require.NoError(t, err)

	got := mgr.GetByHash("hash-copy")
	require.NotNil(t, got)
	got.Description = "被调用方修改"

	again := mgr.GetByHash("hash-copy")
	require.NotNil(t, again)
	assert.Equal(t, "原始描述", again.Description)

	list := mgr.List()
	require.Len(t, list, 1)
	list[0].Description = "列表被修改"
	assert.Equal(t, "原始描述", mgr.List()[0].Description)
}

// TestFindByDescription 覆盖按描述查找以及未找到时的错误。
//
// 回归点：旧代码只有返回 nil 的路径，调用方无法区分"没找到"与"出错"。
func TestFindByDescription(t *testing.T) {
	ctx := context.Background()
	openTestDB(t)

	mgr := NewManager(&config.EmojiConfig{}, t.TempDir())

	// 空库：必须返回可识别的 not found 错误。
	rec, err := mgr.FindByDescription("开心")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmojiNotFound)
	assert.Nil(t, rec)
	assert.Nil(t, mgr.SelectByDescription("开心"))

	_, err = mgr.Register(ctx, &EmojiRecord{FileHash: "hash-emotion", FullPath: "p", Description: "开心,快乐"})
	require.NoError(t, err)

	rec, err = mgr.FindByDescription("开心")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "hash-emotion", rec.FileHash)
}

// TestSelectByDescriptionStableOrder 覆盖同分表情的选择结果稳定可复现。
func TestSelectByDescriptionStableOrder(t *testing.T) {
	ctx := context.Background()
	openTestDB(t)

	mgr := NewManager(&config.EmojiConfig{}, t.TempDir())
	// 两个同分表情，hash 较小的应稳定胜出。
	_, err := mgr.Register(ctx, &EmojiRecord{FileHash: "b-hash", FullPath: "p", Description: "开心"})
	require.NoError(t, err)
	_, err = mgr.Register(ctx, &EmojiRecord{FileHash: "a-hash", FullPath: "p", Description: "开心"})
	require.NoError(t, err)

	for i := 0; i < 5; i++ {
		rec := mgr.SelectByDescription("开心")
		require.NotNil(t, rec)
		assert.Equal(t, "a-hash", rec.FileHash)
	}
}

// TestRunCacheCleanup 覆盖缓存清理：未注册记录、孤儿文件、已注册文件。
func TestRunCacheCleanup(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	dataDir := t.TempDir()
	emojiDir := filepath.Join(dataDir, "emoji")
	require.NoError(t, os.MkdirAll(emojiDir, 0o755))

	old := time.Now().AddDate(0, 0, -10)
	writeAgedFile := func(name string) string {
		path := filepath.Join(emojiDir, name)
		require.NoError(t, os.WriteFile(path, []byte("0123456789"), 0o644))
		require.NoError(t, os.Chtimes(path, old, old))
		return path
	}

	unregisteredPath := writeAgedFile("unregistered.tmp")
	registeredPath := writeAgedFile("registered.tmp")
	orphanPath := writeAgedFile("orphan.tmp")

	require.NoError(t, gdb.Create(&db.Image{
		ImageHash:    "hash-unregistered",
		FullPath:     unregisteredPath,
		ImageType:    db.ImageEmoji,
		IsRegistered: false,
		RecordTime:   old,
	}).Error)
	require.NoError(t, gdb.Create(&db.Image{
		ImageHash:    "hash-registered",
		FullPath:     registeredPath,
		ImageType:    db.ImageEmoji,
		IsRegistered: true,
		RecordTime:   old,
	}).Error)

	result, err := RunCacheCleanup(ctx, config.EmojiCacheCleanupConfig{
		Enabled:                   true,
		EmojiFileRetentionDays:    1,
		NoFileRecordRetentionDays: 30,
	}, dataDir)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.Equal(t, 1, result.RemovedFiles)
	assert.Equal(t, 1, result.MarkedNoFileRecords)
	assert.Equal(t, 1, result.RemovedOrphanFiles)
	assert.Equal(t, int64(20), result.RemovedBytes)

	// 未注册记录的文件被删除，记录被标记为无文件。
	_, statErr := os.Stat(unregisteredPath)
	assert.True(t, os.IsNotExist(statErr))
	var record db.Image
	require.NoError(t, gdb.Where("image_hash = ?", "hash-unregistered").First(&record).Error)
	assert.True(t, record.NoFileFlag)

	// 已注册记录的文件与孤儿文件的处理。
	_, statErr = os.Stat(registeredPath)
	assert.NoError(t, statErr)
	_, statErr = os.Stat(orphanPath)
	assert.True(t, os.IsNotExist(statErr))
}

// TestRunCacheCleanupDisabled 覆盖清理开关关闭时不做任何事。
func TestRunCacheCleanupDisabled(t *testing.T) {
	result, err := RunCacheCleanup(context.Background(), config.EmojiCacheCleanupConfig{Enabled: false}, t.TempDir())
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 0, result.RemovedFiles)
	assert.Equal(t, 0, result.RemovedOrphanFiles)
}

// TestNewManagerEnsureDirError 覆盖目录创建失败不再被静默忽略。
func TestNewManagerEnsureDirError(t *testing.T) {
	// 用一个普通文件占位 dataDir，使其下的 "emoji" 目录无法创建。
	filePath := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(filePath, []byte("x"), 0o644))

	mgr := NewManager(&config.EmojiConfig{}, filePath)
	err := mgr.EnsureDir()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "创建表情包目录失败")
}
