package service

// 记忆宿主服务的单元测试（service.go）。
//
// 关键回归点：关停时必须**关闭 SQLite 连接**。
// 以前 Service.Stop 只调 kernel.Stop（只是把 ready 置 false），
// Kernel.Close（真正关库的）从来没被调用过：
// 进程退出后 memorix.db / -wal / -shm 仍被占用 ——
// Windows 上文件被占用就无法删除或改名，WAL 里的数据也不会被 checkpoint。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/memory/kernel"
)

// newKernel 建一个临时目录上的记忆内核。
func newKernel(t *testing.T) (*kernel.Kernel, config.AMemorixConfig) {
	t.Helper()
	cfg := config.AMemorixConfig{}
	cfg.Storage.DataDir = filepath.Join(t.TempDir(), "a-memorix")
	k, err := kernel.Open(cfg, nil)
	require.NoError(t, err)
	// 内核持有 SQLite 连接；不关的话临时目录清理时会因为文件被占用而失败
	// （Windows 上被占用的文件无法删除）。
	// 已经在 Service.Stop 里关过的情况下，这里再关一次只会返回
	// "database is closed"，忽略即可。
	t.Cleanup(func() { _ = k.Close() })
	return k, cfg
}

// TestServiceStopClosesDatabase 验证关停后数据库连接已关闭。
func TestServiceStopClosesDatabase(t *testing.T) {
	k, cfg := newKernel(t)
	svc := New(k, cfg)
	ctx := context.Background()
	require.NoError(t, svc.Start(ctx))

	// 关停前可以正常访问。
	_, _, err := k.Metadata().ListParagraphs(0, 10)
	require.NoError(t, err)

	require.NoError(t, svc.Stop(ctx))

	// 关停后再访问应当报「已关闭」，而不是继续可用。
	_, _, err = k.Metadata().ListParagraphs(0, 10)
	assert.Error(t, err, "关停后数据库连接应当已关闭")
}

// TestServiceStopIsIdempotent 验证重复关停不报错。
func TestServiceStopIsIdempotent(t *testing.T) {
	k, cfg := newKernel(t)
	svc := New(k, cfg)
	ctx := context.Background()
	require.NoError(t, svc.Start(ctx))
	require.NoError(t, svc.Stop(ctx))
	assert.NoError(t, svc.Stop(ctx), "重复关停应当无副作用")
}

// TestServiceStopBeforeStart 验证没启动就关停不报错。
func TestServiceStopBeforeStart(t *testing.T) {
	k, cfg := newKernel(t)
	svc := New(k, cfg)
	assert.NoError(t, svc.Stop(context.Background()))
}

// TestServiceAutoSave 验证自动保存（WAL checkpoint）可正常执行。
func TestServiceAutoSave(t *testing.T) {
	k, cfg := newKernel(t)
	svc := New(k, cfg)
	ctx := context.Background()
	require.NoError(t, svc.Start(ctx))
	defer func() { _ = svc.Stop(ctx) }()

	assert.NoError(t, svc.AutoSave(ctx))
}

// TestServiceRunMaintenance 验证维护任务可正常执行。
func TestServiceRunMaintenance(t *testing.T) {
	k, cfg := newKernel(t)
	svc := New(k, cfg)
	ctx := context.Background()
	require.NoError(t, svc.Start(ctx))
	defer func() { _ = svc.Stop(ctx) }()

	require.NoError(t, svc.RunMaintenance(ctx))
	assert.False(t, svc.LastMaintenance().IsZero(), "应记录上次维护时间")
}

// TestServiceLastMaintenanceZeroBeforeRun 验证未跑过维护时返回零值。
func TestServiceLastMaintenanceZeroBeforeRun(t *testing.T) {
	k, cfg := newKernel(t)
	svc := New(k, cfg)
	assert.True(t, svc.LastMaintenance().IsZero())
}

// TestServiceKernelAccessor 验证能拿回内核。
func TestServiceKernelAccessor(t *testing.T) {
	k, cfg := newKernel(t)
	svc := New(k, cfg)
	assert.Same(t, k, svc.Kernel())
}

// TestServiceStopStopsBackgroundLoops 验证关停后后台协程退出。
//
// autoSave / maintenance 都是定时循环；关停必须把它们停下来，
// 否则进程退出前它们还在往一个已关闭的数据库上写。
func TestServiceStopStopsBackgroundLoops(t *testing.T) {
	k, cfg := newKernel(t)
	cfg.Advanced.EnableAutoSave = true
	cfg.Advanced.AutoSaveIntervalMinutes = 1
	svc := New(k, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, svc.Start(ctx))

	stopped := make(chan struct{})
	go func() {
		_ = svc.Stop(ctx)
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("关停超时：后台协程可能没有退出")
	}
}
