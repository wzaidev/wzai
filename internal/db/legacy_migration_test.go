package db

// 旧品牌名数据库文件的一次性迁移测试（legacy_migration.go）。
//
// 这是**数据安全**路径：用户机器上已有的数据库文件会被改名并继续使用。
// 一旦这里出错，用户会「数据全没了」—— 所以每一步都要钉住。

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// writeLegacyDB 在指定目录放一个「进程猝死后残留」的旧品牌名数据库。
//
// 关键在于**复现 WAL 里有未合并数据**的状态 —— 那正是迁移最容易丢数据的地方：
// 只把主文件改名、而不管 -wal，那部分已提交的数据就永远没了
// （SQLite 的 WAL 文件名是从数据库文件名派生的，改名后它就变成孤儿）。
//
// 正常关闭数据库会把 WAL checkpoint 掉，场景就不真实了。
// 所以这里的做法是：在一个临时目录里开着库写入数据，
// 然后**直接复制主文件与 -wal 到目标目录**（等价于「进程猝死，文件留在盘上」），
// 最后才关掉原连接 —— 目标目录里的副本始终保持「未合并」的状态。
func writeLegacyDB(t *testing.T, dir string) (mainPath, walPath string) {
	t.Helper()
	liveDir := t.TempDir()
	liveMain := filepath.Join(liveDir, legacyDBFileName)

	dsn := "file:" + liveMain + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(1000)"
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormLogger{}})
	require.NoError(t, err)
	sqlDB, err := gdb.DB()
	require.NoError(t, err)

	require.NoError(t, gdb.Exec(
		"CREATE TABLE IF NOT EXISTS probe (id INTEGER PRIMARY KEY, note TEXT)").Error)
	require.NoError(t, gdb.Exec(
		"INSERT INTO probe (id, note) VALUES (1, '不能丢的数据')").Error)
	// WAL 必须存在 —— 否则说明 WAL 模式没生效，场景就不成立。
	require.FileExists(t, liveMain+"-wal", "WAL 模式应产生 -wal 文件")

	// 复制「磁盘残留」到目标目录。
	mainPath = filepath.Join(dir, legacyDBFileName)
	walPath = mainPath + "-wal"
	copyFileBytes(t, liveMain, mainPath)
	copyFileBytes(t, liveMain+"-wal", walPath)

	// 关掉原连接（只影响 liveDir 里的原件，不影响目标目录里的「残留」）。
	require.NoError(t, sqlDB.Close())
	return mainPath, walPath
}

// copyFileBytes 复制文件字节。
func copyFileBytes(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dst, data, 0o644))
}

// TestMigrateLegacyDBFilePreservesData 验证迁移不丢数据、且不留孤儿文件。
func TestMigrateLegacyDBFilePreservesData(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldWAL := writeLegacyDB(t, dir)

	// 迁移前：旧文件在，新文件不在。
	require.FileExists(t, oldPath)
	require.NoFileExists(t, filepath.Join(dir, DBFileName))

	require.NoError(t, migrateLegacyDBFile(dir))

	// 迁移后：新文件在，旧文件不在。
	newPath := filepath.Join(dir, DBFileName)
	assert.FileExists(t, newPath, "新文件名的数据库应存在")
	assert.NoFileExists(t, oldPath, "旧文件应被改名而不是复制")

	// 边车文件不应留下孤儿。
	assert.NoFileExists(t, oldWAL, "旧 WAL 不应留下孤儿")
	assert.NoFileExists(t, oldPath+"-shm", "旧 SHM 不应留下孤儿")

	// 数据必须还在 —— 打开新文件查那一行。
	dsn := "file:" + newPath + "?_pragma=busy_timeout(1000)"
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormLogger{}})
	require.NoError(t, err)
	sqlDB, err := gdb.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

	var note string
	require.NoError(t, gdb.Raw("SELECT note FROM probe WHERE id = 1").Scan(&note).Error)
	assert.Equal(t, "不能丢的数据", note, "迁移后数据必须完好")
}

// TestMigrateLegacyDBFileIsIdempotentAndSafeWhenAbsent 验证迁移幂等、且没有旧文件时是安全的空操作。
func TestMigrateLegacyDBFileIsIdempotentAndSafeWhenAbsent(t *testing.T) {
	// 场景一：目录里什么都没有 —— 必须是**干净的空操作**，不能凭空造出数据库。
	empty := t.TempDir()
	require.NoError(t, migrateLegacyDBFile(empty))
	assert.NoFileExists(t, filepath.Join(empty, DBFileName), "没有旧文件时不应创建新文件")

	// 场景二：迁移过一次之后再迁移一次 —— 不能报错，也不能把数据弄丢。
	dir := t.TempDir()
	writeLegacyDB(t, dir)
	require.NoError(t, migrateLegacyDBFile(dir))

	newPath := filepath.Join(dir, DBFileName)
	require.FileExists(t, newPath)
	before, err := os.Stat(newPath)
	require.NoError(t, err)

	require.NoError(t, migrateLegacyDBFile(dir), "重复迁移必须安全且幂等")

	after, err := os.Stat(newPath)
	require.NoError(t, err)
	assert.Equal(t, before.Size(), after.Size(), "重复迁移不应改动已迁移的数据库")
}
