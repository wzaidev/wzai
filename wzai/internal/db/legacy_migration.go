package db

// 一次性迁移：把旧品牌名的数据库文件改成新名字。
//
// 这是整个 wzai 模块里**唯一**保留旧品牌名的地方 ——
// 因为「找到用户机器上已有的那个文件」这件事**必须**写出它的名字。
// 等所有用户都升级过之后，这个文件就可以删掉。
//
// 迁移是**数据安全**的，顺序不能换：
//  1. 先用 SQLite 正常打开旧库，执行 `PRAGMA wal_checkpoint(TRUNCATE)`，
//     把 WAL 里**已提交但还没合并进主文件**的事务落回主文件。
//     （只改主文件的名字、而不管 WAL，那部分数据就永远丢了 ——
//     SQLite 的 WAL 文件名是从数据库文件名派生的，改名后它就变成了孤儿。）
//  2. 再改名主文件。
//  3. 最后删掉已经清空的 -wal / -shm 边车文件，避免留下孤儿。
//
// 失败时**返回错误**而不是继续 —— 宁可让启动响亮地失败，
// 也不要静默地建一个空库，让用户以为「数据全没了」。

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// legacyDBFileName 是历史遗留的数据库文件名（旧品牌名）。
//
// 只用于一次性迁移；见本文件顶部说明。
const legacyDBFileName = "MaiBot.db"

// migrateLegacyDBFile 在需要时把旧名字的数据库改成新名字。
//
// 幂等：已经是新名字就直接返回；没有旧文件（首次运行）也直接返回。
func migrateLegacyDBFile(dir string) error {
	newPath := filepath.Join(dir, DBFileName)
	oldPath := filepath.Join(dir, legacyDBFileName)

	if _, err := os.Stat(newPath); err == nil {
		return nil // 已经是新名字，没什么要迁的
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("检查数据库文件失败: %w", err)
	}

	if _, err := os.Stat(oldPath); err != nil {
		if os.IsNotExist(err) {
			return nil // 没有旧文件 —— 全新安装
		}
		return fmt.Errorf("检查旧数据库文件失败: %w", err)
	}

	// 先把 WAL 里的数据落回主文件，再改名。
	if err := checkpointLegacyDB(oldPath); err != nil {
		return fmt.Errorf("迁移旧数据库失败（无法落盘 WAL）: %w", err)
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		return fmt.Errorf("迁移旧数据库失败（改名）: %w", err)
	}
	// 边车文件此时应已被 checkpoint 清空，删掉以免留下孤儿。
	_ = os.Remove(oldPath + "-wal")
	_ = os.Remove(oldPath + "-shm")

	log.Infof("数据库已从旧文件名迁移: %s → %s", oldPath, newPath)
	return nil
}

// checkpointLegacyDB 打开旧库并把 WAL 落回主文件。
//
// 用完即关；不跑 AutoMigrate —— 这里只搬文件，不碰 schema。
func checkpointLegacyDB(p string) error {
	gdb, err := gorm.Open(
		sqlite.Open(fmt.Sprintf("file:%s?_pragma=busy_timeout(1000)", p)),
		&gorm.Config{Logger: gormLogger{}},
	)
	if err != nil {
		return err
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return err
	}
	defer func() { _ = sqlDB.Close() }()
	_, err = sqlDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}
