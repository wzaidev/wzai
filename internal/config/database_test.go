package config

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func clearDatabaseEnv(t *testing.T) {
	t.Helper()
	t.Setenv(DatabaseTypeEnv, "")
	t.Setenv(DatabaseURLEnv, "")
}

// loadConfigWithDatabase 写入指定数据库配置并重新加载，返回配置与错误。
func loadConfigWithDatabase(t *testing.T, dbCfg DatabaseConfig) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	cfg := DefaultConfig()
	cfg.Database = dbCfg
	require.NoError(t, writeTOML(botPath, cfg))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))
	return NewManagerWithPaths(botPath, modelPath).Load()
}

func TestDatabaseDefaultsWhenSectionAbsent(t *testing.T) {
	clearDatabaseEnv(t)
	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	// 模拟旧配置：完全没有 [database] 段。
	require.NoError(t, writeTOML(botPath, map[string]any{
		"bot": map[string]any{"nickname": "旧配置"},
	}))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))

	cfg, err := NewManagerWithPaths(botPath, modelPath).Load()
	require.NoError(t, err)
	assert.Equal(t, DatabaseTypeSQLite, cfg.Database.Type)
	assert.Equal(t, "", cfg.Database.DSN)
	assert.Equal(t, "data/wzai.db", cfg.Database.SQLitePath)
	assert.Equal(t, 4, cfg.Database.MaxOpenConns)
	assert.Equal(t, 2, cfg.Database.MaxIdleConns)
	assert.Equal(t, 3600, cfg.Database.ConnMaxLifetimeSeconds)
}

func TestDatabasePostgresRoundTrip(t *testing.T) {
	clearDatabaseEnv(t)
	dsn := "postgres://user:pass@db.example.com:5432/wzai?sslmode=require"
	cfg, err := loadConfigWithDatabase(t, DatabaseConfig{
		Type:                   DatabaseTypePostgres,
		DSN:                    dsn,
		SQLitePath:             "data/wzai.db",
		MaxOpenConns:           12,
		MaxIdleConns:           6,
		ConnMaxLifetimeSeconds: 900,
	})
	require.NoError(t, err)
	assert.Equal(t, DatabaseTypePostgres, cfg.Database.Type)
	assert.Equal(t, dsn, cfg.Database.DSN)
	assert.Equal(t, 12, cfg.Database.MaxOpenConns)
	assert.Equal(t, 6, cfg.Database.MaxIdleConns)
	assert.Equal(t, 900, cfg.Database.ConnMaxLifetimeSeconds)

	// Save 后重新加载，新字段不丢。
	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))
	m := NewManagerWithPaths(botPath, modelPath)
	require.NoError(t, writeTOML(botPath, cfg))
	_, err = m.Load()
	require.NoError(t, err)
	require.NoError(t, m.Save(cfg))

	reloaded, err := NewManagerWithPaths(botPath, modelPath).Load()
	require.NoError(t, err)
	assert.Equal(t, DatabaseTypePostgres, reloaded.Database.Type)
	assert.Equal(t, dsn, reloaded.Database.DSN)
}

func TestDatabaseValidationRejectsInvalidValues(t *testing.T) {
	clearDatabaseEnv(t)

	_, err := loadConfigWithDatabase(t, DatabaseConfig{Type: "mysql", SQLitePath: "data/wzai.db"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database.type")

	_, err = loadConfigWithDatabase(t, DatabaseConfig{Type: DatabaseTypePostgres, DSN: "", SQLitePath: "data/wzai.db"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database.dsn")

	_, err = loadConfigWithDatabase(t, DatabaseConfig{Type: DatabaseTypePostgres, DSN: "mysql://root@localhost/db"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database.dsn")

	// sqlite_path 留空在归一化时会回落到默认路径；直接校验空值仍应报错。
	err = validateDatabaseConfig(DatabaseConfig{Type: DatabaseTypeSQLite, SQLitePath: "", MaxOpenConns: 4, ConnMaxLifetimeSeconds: 3600})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database.sqlite_path")
}

func TestDatabaseEnvOverrides(t *testing.T) {
	clearDatabaseEnv(t)
	dsn := "postgres://envuser:envpass@localhost:5432/envdb?sslmode=disable"

	// 仅设置 DSN：自动选择 postgres。
	t.Setenv(DatabaseURLEnv, dsn)
	cfg, err := loadConfigWithDatabase(t, DefaultDatabaseConfig())
	require.NoError(t, err)
	assert.Equal(t, DatabaseTypePostgres, cfg.Database.Type)
	assert.Equal(t, dsn, cfg.Database.DSN)

	// 显式类型优先于 DSN 自动推断。
	t.Setenv(DatabaseTypeEnv, DatabaseTypeSQLite)
	cfg, err = loadConfigWithDatabase(t, DefaultDatabaseConfig())
	require.NoError(t, err)
	assert.Equal(t, DatabaseTypeSQLite, cfg.Database.Type)

	// 环境变量覆盖非法配置类型后可以通过校验。
	t.Setenv(DatabaseTypeEnv, DatabaseTypePostgres)
	t.Setenv(DatabaseURLEnv, dsn)
	cfg, err = loadConfigWithDatabase(t, DatabaseConfig{Type: "mysql", SQLitePath: "data/wzai.db"})
	require.NoError(t, err)
	assert.Equal(t, DatabaseTypePostgres, cfg.Database.Type)
	assert.Equal(t, dsn, cfg.Database.DSN)
}
