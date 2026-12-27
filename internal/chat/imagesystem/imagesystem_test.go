package imagesystem

// 图片缓存的边界测试（imagesystem_test.go）。
//
// 两条不变量：
//  1. 缓存条目数有上限，且超限时**按最旧优先**淘汰（不是随便挑一条）；
//  2. 周期清理只删除真正过期的条目，新的条目必须留下。

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
)

// resetImageCache 清空图片缓存（记录与文件），让每个用例从干净状态开始。
func resetImageCache(t *testing.T) *gorm.DB {
	t.Helper()
	gdb, err := db.Get()
	require.NoError(t, err)

	require.NoError(t, gdb.Where("image_type = ?", db.ImageImage).Delete(&db.Image{}).Error)

	dir := filepath.Join(paths.Data(), "images")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		require.NoError(t, os.Remove(filepath.Join(dir, entry.Name())))
	}
	return gdb
}

// cacheImageFixture 是一条缓存图片记录（带缓存文件）。
type cacheImageFixture struct {
	hash     string
	path     string
	lastUsed time.Time
}

// seedCachedImages 写入若干条图片缓存记录（同时落缓存文件）。
//
// lastUsed 依次递增：越靠后写入的越「新」，用于验证淘汰顺序。
func seedCachedImages(t *testing.T, gdb *gorm.DB, count int) []cacheImageFixture {
	t.Helper()
	dir := filepath.Join(paths.Data(), "images")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	base := time.Now().Add(-time.Duration(count+10) * time.Hour)
	out := make([]cacheImageFixture, 0, count)
	for i := 0; i < count; i++ {
		hash := "imgcache" + itoaHelper(i)
		path := filepath.Join(dir, hash+".png")
		require.NoError(t, os.WriteFile(path, []byte("image-bytes"), 0o644))
		lastUsed := base.Add(time.Duration(i) * time.Hour)
		record := db.Image{
			ImageHash:    hash,
			FullPath:     path,
			ImageType:    db.ImageImage,
			Description:  "描述 " + hash,
			VLMProcessed: true,
			RecordTime:   lastUsed,
			LastUsedTime: &lastUsed,
		}
		require.NoError(t, gdb.Create(&record).Error)
		out = append(out, cacheImageFixture{hash: hash, path: path, lastUsed: lastUsed})
	}
	return out
}

// itoaHelper 是本文件专用的整数转字符串（避免与其它测试文件重名冲突）。
func itoaHelper(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for v > 0 {
		pos--
		buf[pos] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[pos:])
}

// TestImageCacheDoesNotGrowWithoutBound 验证缓存条目数有上限且按最旧优先淘汰。
//
// 步骤：
//  1. 写入 12 条缓存记录（各自带缓存文件）；
//  2. 调用 EnforceImageCacheLimit 把上限压到 5；
//  3. 断言：记录数变成 5、被淘汰的是**最旧的那 7 条**（不是随机的）、
//     最新的一条必须留下、被淘汰条目的缓存文件也被删除。
func TestImageCacheDoesNotGrowWithoutBound(t *testing.T) {
	ctx := context.Background()
	gdb := resetImageCache(t)

	const limit = 5
	fixtures := seedCachedImages(t, gdb, 12)
	require.Len(t, fixtures, 12)

	// 初始状态：12 条记录。
	var count int64
	require.NoError(t, gdb.Model(&db.Image{}).Where("image_type = ?", db.ImageImage).Count(&count).Error)
	require.Equal(t, int64(12), count, "初始记录数应为 12")

	// 压到上限。
	removed, err := EnforceImageCacheLimit(ctx, limit)
	require.NoError(t, err)
	assert.Equal(t, 7, removed, "应淘汰 7 条")

	// 记录数必须回到上限。
	require.NoError(t, gdb.Model(&db.Image{}).Where("image_type = ?", db.ImageImage).Count(&count).Error)
	assert.Equal(t, int64(limit), count, "缓存条目数必须受上限约束")

	// 剩下的必须是最新的 limit 条。
	var remaining []db.Image
	require.NoError(t, gdb.Where("image_type = ?", db.ImageImage).Find(&remaining).Error)
	require.Len(t, remaining, limit)
	keptHashes := make(map[string]bool, limit)
	for _, record := range remaining {
		keptHashes[record.ImageHash] = true
	}
	newest := fixtures[len(fixtures)-1]
	for _, fx := range fixtures {
		if fx.lastUsed.Equal(newest.lastUsed) {
			assert.True(t, keptHashes[fx.hash], "最新的条目不应被淘汰：%s", fx.hash)
			continue
		}
		// 只保留最新的 limit 条，其余（更旧的）必须被淘汰。
		isAmongNewest := false
		for _, candidate := range fixtures[len(fixtures)-limit:] {
			if candidate.hash == fx.hash {
				isAmongNewest = true
				break
			}
		}
		if isAmongNewest {
			assert.True(t, keptHashes[fx.hash], "较新的条目不应被淘汰：%s", fx.hash)
		} else {
			assert.False(t, keptHashes[fx.hash], "最旧的条目必须被淘汰：%s", fx.hash)
		}
	}

	// 被淘汰条目的缓存文件也要删掉（文件才是占磁盘的大头）。
	for _, fx := range fixtures {
		if keptHashes[fx.hash] {
			assert.True(t, fileExists(fx.path), "保留条目的缓存文件应存在：%s", fx.hash)
			continue
		}
		assert.False(t, fileExists(fx.path), "被淘汰条目的缓存文件应删除：%s", fx.hash)
	}

	// 不超上限时不应淘汰任何条目。
	removed, err = EnforceImageCacheLimit(ctx, limit)
	require.NoError(t, err)
	assert.Equal(t, 0, removed, "未超上限时不应淘汰")
}

// TestImageCacheCleanupRemovesOnlyStaleEntries 验证清理只删过期条目。
//
// 语料（保留期设为 30 天）：
//   - 过期条目：引用时间是 40 天前 → 文件应被删除、记录被标记为无文件；
//   - 新鲜条目：引用时间是现在 → 文件与记录都必须保留；
//   - 无文件且过期的识别结果记录：应被删除；
//   - 无文件但新鲜的识别结果记录：应保留。
func TestImageCacheCleanupRemovesOnlyStaleEntries(t *testing.T) {
	ctx := context.Background()
	gdb := resetImageCache(t)

	dir := filepath.Join(paths.Data(), "images")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	now := time.Now()
	staleTime := now.AddDate(0, 0, -40)
	freshTime := now.AddDate(0, 0, -1)

	// 过期条目：有文件，且引用时间过期。
	stalePath := filepath.Join(dir, "stalefile.png")
	require.NoError(t, os.WriteFile(stalePath, []byte("old"), 0o644))
	staleUsed := staleTime
	require.NoError(t, gdb.Create(&db.Image{
		ImageHash:    "stale-file",
		FullPath:     stalePath,
		ImageType:    db.ImageImage,
		Description:  "过期条目",
		VLMProcessed: true,
		RecordTime:   staleTime,
		LastUsedTime: &staleUsed,
	}).Error)

	// 新鲜条目：有文件，引用时间很新。
	freshPath := filepath.Join(dir, "freshfile.png")
	require.NoError(t, os.WriteFile(freshPath, []byte("new"), 0o644))
	freshUsed := freshTime
	require.NoError(t, gdb.Create(&db.Image{
		ImageHash:    "fresh-file",
		FullPath:     freshPath,
		ImageType:    db.ImageImage,
		Description:  "新鲜条目",
		VLMProcessed: true,
		RecordTime:   freshTime,
		LastUsedTime: &freshUsed,
	}).Error)

	// 过期识别结果：无文件，且已过无文件保留期。
	staleResultUsed := now.AddDate(0, 0, -40)
	require.NoError(t, gdb.Create(&db.Image{
		ImageHash:    "stale-result",
		FullPath:     filepath.Join(dir, "missing-stale.png"),
		ImageType:    db.ImageImage,
		Description:  "过期识别结果",
		VLMProcessed: true,
		NoFileFlag:   true,
		RecordTime:   staleResultUsed,
		LastUsedTime: &staleResultUsed,
	}).Error)

	// 新鲜识别结果：无文件，但还在保留期内。
	freshResultUsed := now.AddDate(0, 0, -1)
	require.NoError(t, gdb.Create(&db.Image{
		ImageHash:    "fresh-result",
		FullPath:     filepath.Join(dir, "missing-fresh.png"),
		ImageType:    db.ImageImage,
		Description:  "新鲜识别结果",
		VLMProcessed: true,
		NoFileFlag:   true,
		RecordTime:   freshResultUsed,
		LastUsedTime: &freshResultUsed,
	}).Error)

	var before int64
	require.NoError(t, gdb.Model(&db.Image{}).Where("image_type = ?", db.ImageImage).Count(&before).Error)
	require.Equal(t, int64(4), before, "清理前应有 4 条记录")

	// 执行清理：文件保留 30 天，识别结果保留 30 天。
	cfg := imageCacheCleanupConfig(24, true, 30, 30)
	result := RunImageCacheCleanup(ctx, cfg)

	// 过期文件被删除；新鲜文件保留。
	assert.Equal(t, 1, result.RemovedFiles, "应删除 1 个过期文件")
	assert.False(t, fileExists(stalePath), "过期文件应被删除")
	assert.True(t, fileExists(freshPath), "新鲜文件必须保留")

	// 过期的识别结果记录被删除；新鲜的保留。
	//
	// 注意：过期**文件**的那条记录也会被删 —— 阶段一先把它的文件删掉并
	// 标记 no_file_flag，阶段三看到「无文件 + 引用时间也已超过识别结果保留期」
	// 于是把记录一并删除。这是正确的：它既没有文件，描述也早已过期。
	assert.Equal(t, 2, result.RemovedRecords, "应删除 2 条过期记录（过期文件的记录 + 过期识别结果）")
	var after int64
	require.NoError(t, gdb.Model(&db.Image{}).Where("image_type = ?", db.ImageImage).Count(&after).Error)
	assert.Equal(t, int64(2), after, "清理后应剩 2 条记录（新鲜文件 + 新鲜识别结果）")

	var hashes []string
	require.NoError(t, gdb.Model(&db.Image{}).Where("image_type = ?", db.ImageImage).
		Pluck("image_hash", &hashes).Error)
	assert.Contains(t, hashes, "fresh-file", "新鲜文件记录必须保留")
	assert.Contains(t, hashes, "fresh-result", "新鲜识别结果必须保留")
	assert.NotContains(t, hashes, "stale-file", "过期文件记录不应还在")
	assert.NotContains(t, hashes, "stale-result", "过期识别结果应被删除")
}
