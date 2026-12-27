package db

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resetDBConfig(t *testing.T) {
	t.Helper()
	require.NoError(t, Close())
	require.NoError(t, Configure(DefaultOptions()))
	t.Cleanup(func() {
		_ = Close()
		_ = Configure(DefaultOptions())
	})
}

// TestSQLiteCustomPathViaConfigure 验证配置自定义 SQLite 路径后 Open 生效。
func TestSQLiteCustomPathViaConfigure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envDatabaseType, "")
	t.Setenv(envDatabaseURL, "")
	resetDBConfig(t)

	p := filepath.Join(dir, "nested", "custom.db")
	require.NoError(t, Configure(Options{Type: BackendSQLite, SQLitePath: p}))
	gdb, err := Open()
	require.NoError(t, err)
	require.NotNil(t, gdb)
	assert.Equal(t, BackendSQLite, Backend())
	assert.Equal(t, p, Path())
	assert.True(t, gdb.Migrator().HasTable(&Message{}))
	require.FileExists(t, p)
}

// TestPostgresDriverSelectionAndSafePath 验证配置 type=postgres 时选择 PG 后端，
// 且 Path/安全描述不泄露密码。
func TestPostgresDriverSelectionAndSafePath(t *testing.T) {
	t.Setenv(envDatabaseType, "")
	t.Setenv(envDatabaseURL, "")
	resetDBConfig(t)

	dsn := "postgres://alice:s3cr3t-pass@db.example.com:6543/wzai_db?sslmode=require"
	require.NoError(t, Configure(Options{Type: BackendPostgres, DSN: dsn}))
	assert.Equal(t, BackendPostgres, Backend())

	safe, err := describePostgresDSN(dsn)
	require.NoError(t, err)
	assert.Equal(t, "postgres://db.example.com:6543/wzai_db", safe)
	assert.NotContains(t, safe, "s3cr3t-pass")
	assert.NotContains(t, safe, "alice")
	assert.Equal(t, safe, Path())
}

// TestPostgresValidationRejectsEmptyOrInvalidDSN 验证 PG 空 DSN / 非法 DSN 报错。
func TestPostgresValidationRejectsEmptyOrInvalidDSN(t *testing.T) {
	t.Setenv(envDatabaseType, "")
	t.Setenv(envDatabaseURL, "")
	resetDBConfig(t)

	err := Configure(Options{Type: BackendPostgres, DSN: ""})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dsn")

	_, err = resolveOptions(Options{Type: BackendPostgres, DSN: "not-a-postgres-dsn"})
	require.Error(t, err)

	// 非法 DSN 不泄露密码。
	bad := "postgres://user:top-secret@[::1/db"
	err = Configure(Options{Type: BackendPostgres, DSN: bad})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "top-secret")

	// 未知后端类型报错。
	err = Configure(Options{Type: "mysql"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "type")
}

// TestPostgresOpenUnreachableDoesNotLeakPassword 验证几乎没有真实 PG 时，
// 打开不可达实例会返回错误且错误里不含密码。
func TestPostgresOpenUnreachableDoesNotLeakPassword(t *testing.T) {
	t.Setenv(envDatabaseType, "")
	t.Setenv(envDatabaseURL, "")
	resetDBConfig(t)

	dsn := "postgres://bob:very-secret@127.0.0.1:1/wzai?sslmode=disable&connect_timeout=1"
	require.NoError(t, Configure(Options{Type: BackendPostgres, DSN: dsn}))
	_, err := Open()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "very-secret")
	assert.Equal(t, BackendPostgres, Backend())
}

// TestEnvOverrideSelectsPostgres 验证只有 WZAI_DATABASE_URL 时也会选择 postgres。
func TestEnvOverrideSelectsPostgres(t *testing.T) {
	resetDBConfig(t)
	t.Setenv(envDatabaseType, "")
	t.Setenv(envDatabaseURL, "postgres://u:p@localhost:5432/d?sslmode=disable")
	opts, err := resolveOptions(DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, BackendPostgres, opts.Type)
}

// TestDefaultsPreserveLegacySQLite 验证未配置时与旧行为一致。
func TestDefaultsPreserveLegacySQLite(t *testing.T) {
	t.Setenv(envDatabaseType, "")
	t.Setenv(envDatabaseURL, "")
	resetDBConfig(t)

	assert.Equal(t, BackendSQLite, Backend())
	assert.Equal(t, DBFileName, filepath.Base(Path()))
	opts, err := resolveOptions(DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, BackendSQLite, opts.Type)
	assert.Equal(t, 4, opts.MaxOpenConns)
	assert.Equal(t, 2, opts.MaxIdleConns)
	assert.Equal(t, time.Hour, opts.ConnMaxLifetime)
}

// TestPostgresIntegration 仅在提供 WZAI_TEST_POSTGRES_DSN 时运行真实 PG 集成测试。
func TestPostgresIntegration(t *testing.T) {
	dsn := os.Getenv("WZAI_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("未设置 WZAI_TEST_POSTGRES_DSN，跳过真实 PostgreSQL 集成测试")
	}
	t.Setenv(envDatabaseType, "")
	t.Setenv(envDatabaseURL, "")
	resetDBConfig(t)

	require.NoError(t, Configure(Options{Type: BackendPostgres, DSN: dsn}))
	gdb, err := Open()
	require.NoError(t, err)
	require.NotNil(t, gdb)
	assert.Equal(t, BackendPostgres, Backend())
	assert.True(t, gdb.Migrator().HasTable(&Message{}))
	assert.True(t, gdb.Migrator().HasTable(&ChatSession{}))
}
