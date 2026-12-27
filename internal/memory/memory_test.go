package memory

// 记忆子系统顶层入口的单元测试（memory.go）。
//
// 两条不变量：
//  1. Open 打开的内核在 Close 之后**必须释放数据库句柄**
//     （Windows 上文件被占用 → 实例目录删不掉、WAL 不 checkpoint）；
//  2. 入口层对非法输入返回**错误**，不 panic；空内核也不该把调用方带崩。

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// TestOpenCreatesKernelAndClosesCleanly 验证内核生命周期与句柄释放。
func TestOpenCreatesKernelAndClosesCleanly(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "a-memorix")
	cfg := config.AMemorixConfig{
		Plugin:    config.AMemorixPluginConfig{Enabled: true},
		Storage:   config.AMemorixStorageConfig{DataDir: dataDir},
		Embedding: config.AMemorixEmbeddingConfig{Dimension: 8},
	}

	k, err := Open(cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, k)
	assert.False(t, k.IsReady(), "刚打开时不应处于就绪态")

	require.NoError(t, k.Start(context.Background()))
	assert.True(t, k.IsReady(), "Start 后应就绪")

	require.NoError(t, k.Stop(context.Background()))
	assert.False(t, k.IsReady(), "Stop 后不应再就绪")

	require.NoError(t, k.Close())

	// 关停后数据库文件必须可删除：句柄没关的话，Windows 上
	// 文件一直被占用，实例目录清不掉。
	dbPath := filepath.Join(dataDir, "memorix.db")
	if _, statErr := os.Stat(dbPath); statErr == nil {
		assert.NoError(t, os.Remove(dbPath), "关闭内核后记忆数据库仍被占用（句柄没关）")
	}
}

// TestOpenWithUnusableDataDirReturnsError 验证打不开存储目录时报错。
func TestOpenWithUnusableDataDirReturnsError(t *testing.T) {
	// 先造一个普通文件，再把「数据目录」放到它下面 ——
	// MkdirAll 必然失败（父级不是目录）。
	blocker := filepath.Join(t.TempDir(), "占位文件")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))

	cfg := config.AMemorixConfig{
		Plugin:    config.AMemorixPluginConfig{Enabled: true},
		Storage:   config.AMemorixStorageConfig{DataDir: filepath.Join(blocker, "a-memorix")},
		Embedding: config.AMemorixEmbeddingConfig{Dimension: 8},
	}

	var k *Kernel
	var err error
	require.NotPanics(t, func() {
		k, err = Open(cfg, nil)
	}, "打不开存储目录时不应 panic")
	require.Error(t, err, "打不开存储目录应报错")
	assert.Nil(t, k)
}

// TestNewServiceWithNilKernelIsSafe 验证空内核的服务不会 panic。
func TestNewServiceWithNilKernelIsSafe(t *testing.T) {
	svc := NewService(nil, config.AMemorixConfig{})
	require.NotNil(t, svc)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NotPanics(t, func() {
		_ = svc.Stop(ctx)
	}, "空内核的服务 Stop 不应 panic")
}
