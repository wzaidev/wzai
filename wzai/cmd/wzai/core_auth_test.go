package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/internal/accounts"
	"github.com/wzai/wzai/internal/common/logger"
	"github.com/wzai/wzai/internal/config"
	"github.com/wzai/wzai/internal/db"
	"github.com/wzai/wzai/internal/paths"
)

func runBootstrapRoot(t *testing.T, stdin string, args ...string) (int, string) {
	t.Helper()
	tmp, err := os.CreateTemp(t.TempDir(), "stdin-*")
	require.NoError(t, err)
	_, err = tmp.WriteString(stdin)
	require.NoError(t, err)
	_, err = tmp.Seek(0, 0)
	require.NoError(t, err)
	orig := os.Stdin
	os.Stdin = tmp
	defer func() {
		os.Stdin = orig
		_ = tmp.Close()
	}()
	code := 0
	out := captureOutput(t, func() {
		code = cmdCoreAuthBootstrapRoot(args)
	})
	logger.Shutdown()
	return code, out
}

func TestCoreAuthBootstrapRoot(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(paths.InstanceDirectoryEnv, dir)
	t.Setenv("WZAI_SECRET_KEY", "")

	// minimal deploy config with default SQLite database under the instance dir
	mgr := config.NewManager()
	cfg := config.DefaultConfig()
	cfg.Database = config.DefaultDatabaseConfig()
	require.NoError(t, mgr.Save(cfg))
	require.NoError(t, mgr.SaveModelConfig(config.DefaultModelConfig()))

	code, out := runBootstrapRoot(t, "Root#Pw1\n", "--username", "root", "--password-stdin")
	require.Equal(t, 0, code, "output: %s", out)
	assert.Contains(t, out, "root")

	dbPath := filepath.Join(dir, "data", "wzai.db")
	require.FileExists(t, dbPath)
	gdb, err := db.OpenAt(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	var root db.User
	require.NoError(t, gdb.Where("username = ?", "root").First(&root).Error)
	assert.True(t, root.IsRoot)
	assert.Equal(t, "super", root.GroupName)
	assert.True(t, accounts.VerifyPassword("Root#Pw1", root.PasswordHash))
	require.NoError(t, db.Close())

	// second run updates the password of the existing root account
	code, out = runBootstrapRoot(t, "Root#Pw2\n", "--username", "root", "--password-stdin")
	require.Equal(t, 0, code, "output: %s", out)
	gdb, err = db.OpenAt(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, gdb.Where("username = ?", "root").First(&root).Error)
	assert.True(t, accounts.VerifyPassword("Root#Pw2", root.PasswordHash))
	assert.False(t, accounts.VerifyPassword("Root#Pw1", root.PasswordHash))
	var count int64
	require.NoError(t, gdb.Model(&db.User{}).Where("username = ?", "root").Count(&count).Error)
	assert.EqualValues(t, 1, count)

	// --password-stdin is mandatory
	code, out = runBootstrapRoot(t, "x\n", "--username", "root")
	assert.NotEqual(t, 0, code)
	assert.True(t, strings.Contains(out, "password-stdin"))

	// empty password fails non-zero
	code, _ = runBootstrapRoot(t, "\n", "--username", "root", "--password-stdin")
	assert.NotEqual(t, 0, code)

	// custom root username on a fresh instance
	dir2 := t.TempDir()
	t.Setenv(paths.InstanceDirectoryEnv, dir2)
	mgr2 := config.NewManager()
	cfg2 := config.DefaultConfig()
	cfg2.Database = config.DefaultDatabaseConfig()
	require.NoError(t, mgr2.Save(cfg2))
	require.NoError(t, mgr2.SaveModelConfig(config.DefaultModelConfig()))
	code, out = runBootstrapRoot(t, "Admin#Pw3\n", "--username", "admin", "--password-stdin")
	require.Equal(t, 0, code, "output: %s", out)
	assert.Contains(t, out, "admin")
}
