package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// 数据库后端类型。
const (
	DatabaseTypeSQLite   = "sqlite"
	DatabaseTypePostgres = "postgres"
)

// 数据库环境变量覆盖名。
const (
	// DatabaseTypeEnv 覆盖 database.type（sqlite / postgres）。
	DatabaseTypeEnv = "WZAI_DB_TYPE"
	// DatabaseURLEnv 覆盖 database.dsn；若未显式设置 WZAI_DB_TYPE 且连接串是
	// postgres:// 或 postgresql://，会自动切换到 postgres 后端。
	DatabaseURLEnv = "WZAI_DATABASE_URL"
)

// DatabaseConfig 是 [database] 段配置。
//
// 省略整个 [database] 段时使用默认值（SQLite，data/wzai.db），行为与历史版本一致。
type DatabaseConfig struct {
	// Type 是数据库后端：sqlite（默认）或 postgres。
	Type string `toml:"type" json:"type"`
	// DSN 是 PostgreSQL 连接串（如 postgres://user:pass@host:5432/db?sslmode=require）。
	// SQLite 后端忽略该字段。
	DSN string `toml:"dsn" json:"dsn"`
	// SQLitePath 是 SQLite 数据库文件路径；相对路径相对实例根目录解析。
	SQLitePath string `toml:"sqlite_path" json:"sqlite_path"`
	// MaxOpenConns 是最大打开连接数。
	MaxOpenConns int `toml:"max_open_conns" json:"max_open_conns"`
	// MaxIdleConns 是最大空闲连接数。
	MaxIdleConns int `toml:"max_idle_conns" json:"max_idle_conns"`
	// ConnMaxLifetimeSeconds 是连接最长存活时间（秒）。
	ConnMaxLifetimeSeconds int `toml:"conn_max_lifetime_seconds" json:"conn_max_lifetime_seconds"`
}

// DefaultDatabaseConfig 返回数据库配置默认值。
func DefaultDatabaseConfig() DatabaseConfig {
	return DatabaseConfig{
		Type:                   DatabaseTypeSQLite,
		DSN:                    "",
		SQLitePath:             "data/wzai.db",
		MaxOpenConns:           4,
		MaxIdleConns:           2,
		ConnMaxLifetimeSeconds: 3600,
	}
}

// normalizeDatabaseConfig 归一化 [database] 段并应用环境变量覆盖。
func normalizeDatabaseConfig(cfg *DatabaseConfig) {
	defaults := DefaultDatabaseConfig()
	cfg.Type = strings.ToLower(strings.TrimSpace(cfg.Type))
	if cfg.Type == "" {
		cfg.Type = defaults.Type
	}
	cfg.DSN = strings.TrimSpace(cfg.DSN)
	cfg.SQLitePath = strings.TrimSpace(cfg.SQLitePath)
	if cfg.SQLitePath == "" {
		cfg.SQLitePath = defaults.SQLitePath
	}
	if cfg.MaxOpenConns <= 0 {
		cfg.MaxOpenConns = defaults.MaxOpenConns
	}
	if cfg.MaxIdleConns <= 0 {
		cfg.MaxIdleConns = defaults.MaxIdleConns
	}
	if cfg.MaxIdleConns > cfg.MaxOpenConns {
		cfg.MaxIdleConns = cfg.MaxOpenConns
	}
	if cfg.ConnMaxLifetimeSeconds <= 0 {
		cfg.ConnMaxLifetimeSeconds = defaults.ConnMaxLifetimeSeconds
	}
	applyDatabaseEnv(cfg)
}

// applyDatabaseEnv 应用环境变量覆盖。
func applyDatabaseEnv(cfg *DatabaseConfig) {
	dsn := strings.TrimSpace(os.Getenv(DatabaseURLEnv))
	envType := strings.ToLower(strings.TrimSpace(os.Getenv(DatabaseTypeEnv)))
	if dsn != "" {
		cfg.DSN = dsn
		// 只给了 DSN 时按连接串协议自动选择 PostgreSQL。
		if envType == "" && isPostgresDSN(dsn) {
			cfg.Type = DatabaseTypePostgres
		}
	}
	if envType != "" {
		cfg.Type = envType
	}
}

func isPostgresDSN(dsn string) bool {
	lower := strings.ToLower(strings.TrimSpace(dsn))
	return strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://")
}

// validateDatabaseConfig 校验 [database] 段。
func validateDatabaseConfig(cfg DatabaseConfig) error {
	switch cfg.Type {
	case DatabaseTypeSQLite:
		if strings.TrimSpace(cfg.SQLitePath) == "" {
			return errors.New("配置校验失败: database.sqlite_path 不能为空")
		}
	case DatabaseTypePostgres:
		dsn := strings.TrimSpace(cfg.DSN)
		if dsn == "" {
			return errors.New("配置校验失败: database.type=postgres 时 database.dsn 不能为空")
		}
		if !isPostgresDSN(dsn) {
			return fmt.Errorf("配置校验失败: database.dsn 必须以 postgres:// 或 postgresql:// 开头")
		}
		u, err := url.Parse(dsn)
		if err != nil {
			return fmt.Errorf("配置校验失败: database.dsn 格式非法: %v", err)
		}
		if u.Host == "" {
			return errors.New("配置校验失败: database.dsn 缺少主机名")
		}
	default:
		return fmt.Errorf("配置校验失败: database.type 取值非法: %q（应为 sqlite 或 postgres）", cfg.Type)
	}
	if cfg.MaxOpenConns <= 0 {
		return errors.New("配置校验失败: database.max_open_conns 必须大于 0")
	}
	if cfg.MaxIdleConns < 0 {
		return errors.New("配置校验失败: database.max_idle_conns 不能为负数")
	}
	if cfg.ConnMaxLifetimeSeconds <= 0 {
		return errors.New("配置校验失败: database.conn_max_lifetime_seconds 必须大于 0")
	}
	return nil
}
