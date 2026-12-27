package db

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/jackc/pgx/v5"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/paths"
)

// DBFileName 是数据库文件名。
const DBFileName = "wzai.db"

// SchemaVersion 是当前 schema 版本号，对应 Python 版迁移终点。
const SchemaVersion = 47

// 数据库后端类型。
const (
	BackendSQLite   = "sqlite"
	BackendPostgres = "postgres"
)

// 数据库环境变量覆盖名（与 config 包保持一致）。
const (
	envDatabaseType = config.DatabaseTypeEnv
	envDatabaseURL  = config.DatabaseURLEnv
)

// Options 是数据库打开参数。
type Options struct {
	Type            string
	DSN             string
	SQLitePath      string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

// DefaultOptions 返回与历史行为一致的默认数据库参数（SQLite data/wzai.db，4/2/1h）。
func DefaultOptions() Options {
	return Options{
		Type:            BackendSQLite,
		SQLitePath:      "data/wzai.db",
		MaxOpenConns:    4,
		MaxIdleConns:    2,
		ConnMaxLifetime: time.Hour,
	}
}

// OptionsFromConfig 把 [database] 配置转换为 db.Options。
func OptionsFromConfig(cfg config.DatabaseConfig) Options {
	return Options{
		Type:            cfg.Type,
		DSN:             cfg.DSN,
		SQLitePath:      cfg.SQLitePath,
		MaxOpenConns:    cfg.MaxOpenConns,
		MaxIdleConns:    cfg.MaxIdleConns,
		ConnMaxLifetime: time.Duration(cfg.ConnMaxLifetimeSeconds) * time.Second,
	}
}

var (
	mu               sync.RWMutex
	instance         *gorm.DB
	configured       bool
	dbPath           string
	backend          string
	configuredOption = DefaultOptions()
	log              = logger.Get("database")
)

// IsOpen reports whether a database connection is currently open.
func IsOpen() bool {
	mu.RLock()
	defer mu.RUnlock()
	return instance != nil
}

// IsConfigured reports whether Configure has been called explicitly.
func IsConfigured() bool {
	mu.RLock()
	defer mu.RUnlock()
	return configured
}

// Configure 设置后续 Open/Get 使用的数据库参数。
//
// 必须在 Open/Get 之前调用；已打开的实例不受影响（需先 Close）。
func Configure(opts Options) error {
	normalized := normalizeOptions(opts)
	resolved, err := resolveOptions(normalized)
	if err != nil {
		return err
	}
	mu.Lock()
	configuredOption = resolved
	configured = true
	mu.Unlock()
	return nil
}

// Backend 返回当前生效的数据库后端类型（sqlite / postgres）。
func Backend() string {
	mu.RLock()
	defer mu.RUnlock()
	if backend != "" {
		return backend
	}
	if opts, err := resolveOptions(configuredOption); err == nil {
		return opts.Type
	}
	return normalizeOptions(configuredOption).Type
}

func normalizeOptions(opts Options) Options {
	defaults := DefaultOptions()
	opts.Type = strings.ToLower(strings.TrimSpace(opts.Type))
	if opts.Type == "" {
		opts.Type = defaults.Type
	}
	opts.DSN = strings.TrimSpace(opts.DSN)
	opts.SQLitePath = strings.TrimSpace(opts.SQLitePath)
	if opts.SQLitePath == "" {
		opts.SQLitePath = defaults.SQLitePath
	}
	if opts.MaxOpenConns <= 0 {
		opts.MaxOpenConns = defaults.MaxOpenConns
	}
	if opts.MaxIdleConns <= 0 {
		opts.MaxIdleConns = defaults.MaxIdleConns
	}
	if opts.MaxIdleConns > opts.MaxOpenConns {
		opts.MaxIdleConns = opts.MaxOpenConns
	}
	if opts.ConnMaxLifetime <= 0 {
		opts.ConnMaxLifetime = defaults.ConnMaxLifetime
	}
	return opts
}

func isPostgresDSN(dsn string) bool {
	lower := strings.ToLower(strings.TrimSpace(dsn))
	return strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://")
}

// resolveOptions 归一化参数、应用环境变量覆盖并校验。
func resolveOptions(cfg Options) (Options, error) {
	opts := cfg
	dsn := strings.TrimSpace(os.Getenv(envDatabaseURL))
	envType := strings.ToLower(strings.TrimSpace(os.Getenv(envDatabaseType)))
	if dsn != "" {
		opts.DSN = dsn
		if envType == "" && isPostgresDSN(dsn) {
			opts.Type = BackendPostgres
		}
	}
	if envType != "" {
		opts.Type = envType
	}
	opts = normalizeOptions(opts)

	switch opts.Type {
	case BackendSQLite:
		opts.SQLitePath = resolveSQLitePath(opts.SQLitePath)
	case BackendPostgres:
		if opts.DSN == "" {
			return Options{}, errors.New("数据库配置错误: type=postgres 时 dsn 不能为空（可设置 database.dsn 或 WZAI_DATABASE_URL）")
		}
		if _, err := describePostgresDSN(opts.DSN); err != nil {
			return Options{}, err
		}
	default:
		return Options{}, fmt.Errorf("数据库配置错误: type 取值非法: %q（应为 sqlite 或 postgres）", opts.Type)
	}
	return opts, nil
}

// resolveSQLitePath 解析 SQLite 路径：相对路径相对实例根目录。
func resolveSQLitePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		p = DefaultOptions().SQLitePath
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(paths.InstanceRoot(), p)
}

func defaultSQLitePath() string {
	return resolveSQLitePath(DefaultOptions().SQLitePath)
}

func isDefaultSQLitePath(p string) bool {
	return filepath.Clean(p) == filepath.Clean(defaultSQLitePath())
}

// describePostgresDSN 返回不含账号密码的 PostgreSQL 安全描述。
func describePostgresDSN(dsn string) (string, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return "", errors.New("PostgreSQL DSN 不能为空")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return "", fmt.Errorf("PostgreSQL DSN 无效: %s", redactSecrets(err.Error(), dsn))
	}
	host := cfg.Host
	if host == "" {
		host = "localhost"
	}
	port := cfg.Port
	if port == 0 {
		port = 5432
	}
	database := cfg.Database
	if database == "" {
		database = ""
	}
	return fmt.Sprintf("postgres://%s/%s", net.JoinHostPort(host, strconv.Itoa(int(port))), url.PathEscape(database)), nil
}

// redactSecrets 从错误文本里去掉 DSN 中的密码，避免日志/报错泄露凭据。
func redactSecrets(msg, dsn string) string {
	if msg == "" || dsn == "" {
		return msg
	}
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			msg = strings.ReplaceAll(msg, pw, "***")
		}
	}
	lower := strings.ToLower(dsn)
	if idx := strings.Index(lower, "password="); idx >= 0 {
		rest := dsn[idx+len("password="):]
		end := strings.IndexAny(rest, " \t\r\n")
		pw := rest
		if end >= 0 {
			pw = rest[:end]
		}
		pw = strings.Trim(pw, "'\"")
		if pw != "" {
			msg = strings.ReplaceAll(msg, pw, "***")
		}
	}
	return msg
}

// Path 返回数据库路径（SQLite）或安全描述（PostgreSQL，不含密码）。
func Path() string {
	mu.RLock()
	defer mu.RUnlock()
	if dbPath != "" {
		return dbPath
	}
	opts, err := resolveOptions(configuredOption)
	if err == nil {
		if opts.Type == BackendPostgres {
			if d, derr := describePostgresDSN(opts.DSN); derr == nil {
				return d
			}
			return "postgres"
		}
		_ = paths.EnsureDir(filepath.Dir(opts.SQLitePath))
		return opts.SQLitePath
	}
	if normalizeOptions(configuredOption).Type == BackendPostgres {
		return "postgres"
	}
	p := resolveSQLitePath(configuredOption.SQLitePath)
	_ = paths.EnsureDir(filepath.Dir(p))
	return p
}

// Open 打开（必要时创建）数据库，执行迁移与连接池配置。
func Open() (*gorm.DB, error) {
	mu.Lock()
	defer mu.Unlock()
	if instance != nil {
		return instance, nil
	}
	opts, err := resolveOptions(configuredOption)
	if err != nil {
		return nil, err
	}
	if opts.Type == BackendPostgres {
		return openPostgresLocked(opts)
	}
	p := opts.SQLitePath
	// 旧品牌名的数据库改名迁移只对默认 SQLite 文件启用（PostgreSQL 不执行）。
	// 迁移失败时这里直接报错 —— 宁可启动失败，也不要静默地用一个空库
	// 让用户以为「数据全没了」。
	if isDefaultSQLitePath(p) {
		if err := migrateLegacyDBFile(filepath.Dir(p)); err != nil {
			return nil, err
		}
	}
	return openSQLiteLocked(p, opts)
}

// OpenAt 打开指定路径的 SQLite 数据库（测试用）。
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
		if backend != BackendSQLite || dbPath != p {
			return nil, fmt.Errorf("数据库已打开在 %s，无法再打开 %s（请先 Close）", dbPath, p)
		}
		return instance, nil
	}
	opts := DefaultOptions()
	opts.SQLitePath = p
	return openSQLiteLocked(p, opts)
}

func applyPool(sqlDB interface {
	SetMaxOpenConns(int)
	SetMaxIdleConns(int)
	SetConnMaxLifetime(time.Duration)
}, opts Options) {
	sqlDB.SetMaxOpenConns(opts.MaxOpenConns)
	sqlDB.SetMaxIdleConns(opts.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(opts.ConnMaxLifetime)
}

func openSQLiteLocked(p string, opts Options) (*gorm.DB, error) {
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
	applyPool(sqlDB, opts)

	if err := gdb.AutoMigrate(AllModels()...); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("数据库迁移失败: %w", err)
	}
	if err := ensureRuntimeIndexes(gdb); err != nil {
		log.Warnf("运行时索引创建未完成: %v", err)
	}
	instance = gdb
	dbPath = p
	backend = BackendSQLite
	log.Infof("数据库就绪 [sqlite]: %s (schema v%d)", p, SchemaVersion)
	return gdb, nil
}

func openPostgresLocked(opts Options) (*gorm.DB, error) {
	display, err := describePostgresDSN(opts.DSN)
	if err != nil {
		return nil, err
	}
	gdb, err := gorm.Open(postgres.Open(opts.DSN), &gorm.Config{
		Logger:                                   gormLogger{},
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return nil, fmt.Errorf("打开 PostgreSQL 数据库失败: %s", redactSecrets(err.Error(), opts.DSN))
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, fmt.Errorf("获取数据库连接失败: %w", err)
	}
	applyPool(sqlDB, opts)

	if err := gdb.AutoMigrate(AllModels()...); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("数据库迁移失败: %w", err)
	}
	if err := ensureRuntimeIndexes(gdb); err != nil {
		log.Warnf("运行时索引创建未完成: %v", err)
	}
	instance = gdb
	dbPath = display
	backend = BackendPostgres
	log.Infof("数据库就绪 [postgres]: %s (schema v%d)", display, SchemaVersion)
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
		backend = ""
		return err
	}
	instance = nil
	dbPath = ""
	backend = ""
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
