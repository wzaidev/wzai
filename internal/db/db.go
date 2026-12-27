package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/paths"
)

// DBFileName 是数据库文件名。
const DBFileName = "wzai.db"

// SchemaVersion 是当前 schema 版本号，对应 Python 版迁移终点。
const SchemaVersion = 47

var (
	mu       sync.RWMutex
	instance *gorm.DB
	dbPath   string
	log      = logger.Get("database")
)

// Path 返回数据库文件路径。
func Path() string {
	mu.RLock()
	defer mu.RUnlock()
	if dbPath != "" {
		return dbPath
	}
	return filepath.Join(paths.Data(), DBFileName)
}

// Open 打开（必要时创建）数据库，执行 PRAGMA 与自动迁移。
func Open() (*gorm.DB, error) {
	mu.Lock()
	defer mu.Unlock()
	if instance != nil {
		return instance, nil
	}
	dir := paths.Data()
	// 旧品牌名的数据库先改名（数据安全的迁移，见 legacy_migration.go）。
	// 迁移失败时这里直接报错 —— 宁可启动失败，也不要静默地用一个空库
	// 让用户以为「数据全没了」。
	if err := migrateLegacyDBFile(dir); err != nil {
		return nil, err
	}
	p := filepath.Join(dir, DBFileName)
	return openLocked(p)
}

// OpenAt 打开指定路径的数据库（测试用）。
//
// 注意：数据库是**进程级单例** —— 已经打开时本函数直接返回那一个实例，
// **忽略这里传入的路径**。以前这是静默的：某个测试忘了关闭库，
// 后面所有测试都会拿到同一个「上一个」数据库，于是断言的是别的测试的
// 数据，却完全看不出异常（曾经就是这样造成跨包偶发失败的）。
//
// 现在路径不同会直接报错：宁可让测试响亮地失败，也不要静默地测错东西。
// 测试里请像这样用：
//
//	_, err := db.OpenAt(filepath.Join(t.TempDir(), "x.db"))
//	t.Cleanup(func() { _ = db.Close() })
func OpenAt(p string) (*gorm.DB, error) {
	mu.Lock()
	defer mu.Unlock()
	if instance != nil {
		if dbPath != p {
			return nil, fmt.Errorf("数据库已打开在 %s，无法再打开 %s（请先 Close）", dbPath, p)
		}
		return instance, nil
	}
	return openLocked(p)
}

func openLocked(p string) (*gorm.DB, error) {
	if err := paths.EnsureDir(filepath.Dir(p)); err != nil {
		return nil, fmt.Errorf("创建数据库目录失败: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(1000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-64000)", p)
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:                                   gormLogger{},
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, fmt.Errorf("获取数据库连接失败: %w", err)
	}
	sqlDB.SetMaxOpenConns(4)
	sqlDB.SetMaxIdleConns(2)
	sqlDB.SetConnMaxLifetime(time.Hour)

	if err := gdb.AutoMigrate(AllModels()...); err != nil {
		return nil, fmt.Errorf("数据库迁移失败: %w", err)
	}
	if err := ensureRuntimeIndexes(gdb); err != nil {
		log.Warnf("运行时索引创建未完成: %v", err)
	}
	instance = gdb
	dbPath = p
	log.Infof("数据库就绪: %s (schema v%d)", p, SchemaVersion)
	return gdb, nil
}

// ensureRuntimeIndexes 创建不改变 schema 版本的性能索引。
func ensureRuntimeIndexes(gdb *gorm.DB) error {
	stmts := []string{
		`CREATE INDEX IF NOT EXISTS ix_jargons_status_count_id ON jargons (is_jargon, count DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS ix_jargons_global_count_id ON jargons (is_global, count DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS ix_jargons_complete_count_id ON jargons (is_complete, count DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS ix_mai_messages_session_id_timestamp ON mai_messages (session_id, timestamp DESC)`,
		`CREATE INDEX IF NOT EXISTS ix_mai_messages_statistics_time ON mai_messages (COALESCE(received_at, timestamp))`,
		`CREATE INDEX IF NOT EXISTS ix_tool_records_tool_name_timestamp ON tool_records (tool_name, timestamp)`,
	}
	for _, stmt := range stmts {
		if err := gdb.Exec(stmt).Error; err != nil {
			return err
		}
	}
	return nil
}

// Get 返回已打开的数据库句柄，未打开时自动打开。
func Get() (*gorm.DB, error) {
	mu.RLock()
	inst := instance
	mu.RUnlock()
	if inst != nil {
		return inst, nil
	}
	return Open()
}

// Close 关闭数据库连接。
func Close() error {
	mu.Lock()
	defer mu.Unlock()
	if instance == nil {
		return nil
	}
	sqlDB, err := instance.DB()
	if err != nil {
		instance = nil
		dbPath = ""
		return err
	}
	instance = nil
	dbPath = ""
	return sqlDB.Close()
}

// Transaction 在事务中执行 fn。
func Transaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	gdb, err := Get()
	if err != nil {
		return err
	}
	return gdb.WithContext(ctx).Transaction(fn)
}

// ErrNotFound 表示记录不存在。
var ErrNotFound = gorm.ErrRecordNotFound

// IsNotFound 判断是否为记录不存在错误。
func IsNotFound(err error) bool { return errors.Is(err, gorm.ErrRecordNotFound) }

// gormLogger 把 GORM 日志接入统一日志系统。
type gormLogger struct{}

// LogMode 返回自身（级别由统一日志系统控制）。
func (gormLogger) LogMode(gormlogger.LogLevel) gormlogger.Interface { return gormLogger{} }

// Info 记录信息日志。
func (gormLogger) Info(ctx context.Context, msg string, data ...any) { log.Debugf(msg, data...) }

// Warn 记录警告日志。
func (gormLogger) Warn(ctx context.Context, msg string, data ...any) { log.Warnf(msg, data...) }

// Error 记录错误日志。
func (gormLogger) Error(ctx context.Context, msg string, data ...any) { log.Errorf(msg, data...) }

// Trace 记录 SQL 跟踪信息。
func (gormLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if err == nil {
		return
	}
	sql, _ := fc()
	log.Warnf("SQL 执行失败: %v | %s", err, sql)
}
