package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
)

// TestMain 把实例目录固定到临时目录，避免启动维护测试写进源码树或共享数据目录。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "wzai-app-instance-*")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv(paths.InstanceDirectoryEnv, dir)
	paths.InstanceRoot()
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// startupMaintenanceProbe 记录维护函数是否被调用。
type startupMaintenanceProbe struct {
	mu        sync.Mutex
	calls     int
	returnErr error
	lastCtx   context.Context
}

func (p *startupMaintenanceProbe) run(ctx context.Context) error {
	p.mu.Lock()
	p.calls++
	p.lastCtx = ctx
	returnErr := p.returnErr
	p.mu.Unlock()
	return returnErr
}

func (p *startupMaintenanceProbe) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// startupServiceProbe 验证维护失败发生在服务启动之前。
type startupServiceProbe struct {
	mu      sync.Mutex
	started bool
}

func (p *startupServiceProbe) Name() string { return "startup-maintenance-after" }

func (p *startupServiceProbe) Start(context.Context) error {
	p.mu.Lock()
	p.started = true
	p.mu.Unlock()
	return nil
}

func (p *startupServiceProbe) Stop(context.Context) error { return nil }

func (p *startupServiceProbe) wasStarted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.started
}

// TestInitializeFailsBeforeServicesWhenMaintenanceFails 验证生产 Initialize 接线：
// VACUUM 维护失败时中止启动，已注册服务不启动，错误不静默。
func TestInitializeFailsBeforeServicesWhenMaintenanceFails(t *testing.T) {
	dir := t.TempDir()
	cfgMgr := config.NewManagerWithPaths(
		filepath.Join(dir, "bot_config.toml"),
		filepath.Join(dir, "model_config.toml"),
	)
	_, err := cfgMgr.Load()
	require.NoError(t, err)

	probe := &startupMaintenanceProbe{returnErr: errors.New("forced maintenance failure")}
	service := &startupServiceProbe{}
	system := New()
	system.cfg = cfgMgr
	system.services = append(system.services, service)
	system.startupMaintenance = probe.run

	err = system.Initialize(context.Background())
	require.ErrorContains(t, err, "forced maintenance failure")
	require.ErrorContains(t, err, "启动数据库维护失败")
	assert.Equal(t, 1, probe.callCount(), "Initialize 必须真的调用启动维护")
	assert.False(t, service.wasStarted(), "维护失败后不得启动后续服务")

	t.Cleanup(func() {
		_ = dbCloseForTest()
		logger.Shutdown()
	})
}

// TestRunStartupMaintenanceUsesInjectedRunner 验证注入接缝本身可测试且传透取消上下文。
func TestRunStartupMaintenanceUsesInjectedRunner(t *testing.T) {
	probe := &startupMaintenanceProbe{}
	system := New()
	system.startupMaintenance = probe.run

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, system.runStartupMaintenance(ctx))
	assert.Equal(t, 1, probe.callCount())
	assert.ErrorIs(t, probe.lastCtx.Err(), context.Canceled)
}

// TestScheduleImageMaintenanceLogsFailure 验证图片规整是可取消后台任务且失败有日志。
func TestScheduleImageMaintenanceLogsFailure(t *testing.T) {
	var buf bytes.Buffer
	logger.SetConsoleWriter(&buf)
	t.Cleanup(func() { logger.SetConsoleWriter(os.Stdout) })

	dir := t.TempDir()
	cfgMgr := config.NewManagerWithPaths(
		filepath.Join(dir, "bot_config.toml"),
		filepath.Join(dir, "model_config.toml"),
	)
	_, err := cfgMgr.Load()
	require.NoError(t, err)

	probe := &startupMaintenanceProbe{returnErr: errors.New("forced image maintenance failure")}
	system := New()
	system.cfg = cfgMgr
	system.imageMaintenance = probe.run

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	system.ScheduleTasks(ctx)
	require.Eventually(t, func() bool { return probe.callCount() == 1 }, 2*time.Second, 2*time.Millisecond)
	system.periodics.StopAll()

	assert.Contains(t, buf.String(), "image_storage_path_normalization")
	assert.Contains(t, buf.String(), "forced image maintenance failure", "后台任务失败必须写入日志")
}

// TestScheduleImageMaintenanceIsCancellable 验证一次性任务通过 periodics 取消并等待退出。
func TestScheduleImageMaintenanceIsCancellable(t *testing.T) {
	dir := t.TempDir()
	cfgMgr := config.NewManagerWithPaths(
		filepath.Join(dir, "bot_config.toml"),
		filepath.Join(dir, "model_config.toml"),
	)
	_, err := cfgMgr.Load()
	require.NoError(t, err)

	probe := &startupMaintenanceProbe{}
	system := New()
	system.cfg = cfgMgr
	system.imageMaintenance = func(ctx context.Context) error {
		if err := probe.run(ctx); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	system.ScheduleTasks(ctx)
	require.Eventually(t, func() bool { return probe.callCount() == 1 }, 2*time.Second, 2*time.Millisecond)
	cancel()
	system.periodics.StopAll()
	assert.ErrorIs(t, probe.lastCtx.Err(), context.Canceled)
}

func dbCloseForTest() error {
	// Initialize 在维护失败后返回前尚未关库；测试负责释放单例句柄。
	return db.Close()
}
