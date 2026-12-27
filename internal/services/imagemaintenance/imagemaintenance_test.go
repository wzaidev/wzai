package imagemaintenance

// 图片存储路径规整任务的单元测试（imagemaintenance.go）。
//
// 此前这个包只是「直接标记完成」的空壳：任务记录写上 done，
// 但 images.full_path 一条都没改 —— 升级换实例目录后，
// 图片明明在磁盘上，却因为路径失效而查不到。

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
)

// TestMain 把实例目录指向临时目录，避免测试写进源码树。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "imagemaint-instance-*")
	if err != nil {
		panic(err)
	}
	// 必须在第一次解析路径之前设置。
	_ = os.Setenv(paths.InstanceDirectoryEnv, dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// newTestDB 建立临时数据库。
func newTestDB(t *testing.T) {
	t.Helper()
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "img.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
}

// seedImage 插入一条图片记录。
func seedImage(t *testing.T, hash, fullPath string) {
	t.Helper()
	gdb, err := db.Get()
	require.NoError(t, err)
	require.NoError(t, gdb.Create(&db.Image{
		ImageHash: hash,
		FullPath:  fullPath,
	}).Error)
}

// imagePathOf 读回记录的路径。
func imagePathOf(t *testing.T, hash string) string {
	t.Helper()
	gdb, err := db.Get()
	require.NoError(t, err)
	var img db.Image
	require.NoError(t, gdb.Where("image_hash = ?", hash).First(&img).Error)
	return img.FullPath
}

// TestCanonicalPathMovesToCurrentDir 验证旧路径的目录被归位、文件名不变。
func TestCanonicalPathMovesToCurrentDir(t *testing.T) {
	old := filepath.Join("C:", "old-instance", "data", "images", "abc123.png")
	got := canonicalPath(old)
	assert.Equal(t, filepath.Join(imageDir(), "abc123.png"), got)
	assert.Equal(t, "abc123.png", filepath.Base(got), "文件名必须保持不变")
}

// TestCanonicalPathKeepsCanonical 验证已经是新格式的路径原样返回。
func TestCanonicalPathKeepsCanonical(t *testing.T) {
	canonical := filepath.Join(imageDir(), "abc123.png")
	assert.Equal(t, canonical, canonicalPath(canonical))
}

// TestCanonicalPathEmpty 验证空路径不被瞎改。
func TestCanonicalPathEmpty(t *testing.T) {
	assert.Equal(t, "", canonicalPath(""))
}

// TestRunIfNeededNormalizesPaths 验证旧路径被真正改写。
func TestRunIfNeededNormalizesPaths(t *testing.T) {
	newTestDB(t)
	seedImage(t, "h1", filepath.Join("C:", "old", "images", "h1.png"))
	seedImage(t, "h2", filepath.Join(imageDir(), "h2.png"))

	require.NoError(t, RunIfNeeded(context.Background()))

	assert.Equal(t, filepath.Join(imageDir(), "h1.png"), imagePathOf(t, "h1"), "旧路径应被规整")
	assert.Equal(t, filepath.Join(imageDir(), "h2.png"), imagePathOf(t, "h2"), "已是新格式的路径不变")
}

// TestRunIfNeededRecordsStats 验证统计被记录下来并能被读回。
func TestRunIfNeededRecordsStats(t *testing.T) {
	newTestDB(t)
	seedImage(t, "h1", filepath.Join("C:", "old", "images", "h1.png"))
	seedImage(t, "h2", filepath.Join("C:", "old", "images", "h2.png"))
	seedImage(t, "h3", filepath.Join(imageDir(), "h3.png"))

	require.NoError(t, RunIfNeeded(context.Background()))

	state, err := GetState(context.Background())
	require.NoError(t, err)
	assert.Equal(t, phaseDone, state.Phase)
	assert.Equal(t, statusDone, state.Status)
	assert.Equal(t, 3, state.ScannedRecords, "应统计扫描条数")
	assert.Equal(t, 2, state.ConvertedRecords, "应统计改写条数")
}

// TestRunIfNeededIsIdempotent 验证重复执行不会重复改写。
func TestRunIfNeededIsIdempotent(t *testing.T) {
	newTestDB(t)
	seedImage(t, "h1", filepath.Join("C:", "old", "images", "h1.png"))

	require.NoError(t, RunIfNeeded(context.Background()))
	first := imagePathOf(t, "h1")

	require.NoError(t, RunIfNeeded(context.Background()))
	assert.Equal(t, first, imagePathOf(t, "h1"))

	state, err := GetState(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, state.ConvertedRecords, "第二次执行不应再改写")
}

// TestGetStateWithoutTask 验证没有任务记录时返回「尚未开始」。
func TestGetStateWithoutTask(t *testing.T) {
	newTestDB(t)
	state, err := GetState(context.Background())
	require.NoError(t, err)
	assert.Equal(t, phaseNormalize, state.Phase, "没有记录意味着还没开始，而不是已完成")
	assert.Equal(t, statusPending, state.Status)
}
