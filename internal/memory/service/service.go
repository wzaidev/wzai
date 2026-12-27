// Package service 管理记忆系统的宿主生命周期、自动保存与维护任务。
//
// 对应 Python 版 A_memorix/host_service.py 的 AMemorixHostService：
//   - Start/Stop 生命周期；
//   - 定时 auto-save（WAL checkpoint）；
//   - 维护任务（向量回填、情景重建、删除清理）。
package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/memory/kernel"
)

var log = logger.Get("memory.service")

// Service 是记忆系统的宿主服务。
type Service struct {
	kernel *kernel.Kernel
	cfg    config.AMemorixConfig

	mu              sync.Mutex
	cancel          context.CancelFunc
	wg              sync.WaitGroup
	running         bool
	lastMaintenance time.Time
}

// New 创建宿主服务。
func New(k *kernel.Kernel, cfg config.AMemorixConfig) *Service {
	return &Service{kernel: k, cfg: cfg}
}

// Start 启动后台自动保存与维护协程。
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return nil
	}

	childCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.running = true

	if err := s.kernel.Start(childCtx); err != nil {
		cancel()
		s.running = false
		return fmt.Errorf("启动记忆内核失败: %w", err)
	}

	// 自动保存协程
	if s.cfg.Advanced.EnableAutoSave {
		interval := time.Duration(s.cfg.Advanced.AutoSaveIntervalMinutes) * time.Minute
		if interval <= 0 {
			interval = 10 * time.Minute
		}
		s.wg.Add(1)
		go s.autoSaveLoop(childCtx, interval)
	}

	// 维护协程（每 30 分钟）
	s.wg.Add(1)
	go s.maintenanceLoop(childCtx, 30*time.Minute)

	log.Info("记忆宿主服务已启动")
	return nil
}

// Stop 停止后台协程并关闭内核。
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	cancel := s.cancel
	running := s.running
	s.running = false
	s.cancel = nil
	s.mu.Unlock()

	var stopErr error
	if running {
		if cancel != nil {
			cancel()
		}

		// 等待协程退出（带超时）
		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			log.Warn("等待记忆后台协程退出超时")
		}

		if err := s.kernel.Stop(ctx); err != nil {
			// 记下来但**继续往下走**：下面还要关数据库，
			// 直接 return 会把句柄漏在磁盘上。
			stopErr = err
		}
	}

	// 关掉 SQLite 连接。
	//
	// **即使服务从没运行过也要关**：内核是在 Start 之前就打开的，
	// 句柄不关的话，记忆库（含 memorix.db / -wal / -shm）会一直被进程占着：
	// Windows 上文件被占用后无法删除或改名（WAL 数据也不会被 checkpoint），
	// 进程退出后这些文件还会一直留在磁盘上。
	if s.kernel != nil {
		if err := s.kernel.Close(); err != nil {
			log.Warnf("关闭记忆数据库失败: %v", err)
		}
	}
	log.Info("记忆宿主服务已停止")
	return stopErr
}

// autoSaveLoop 定期执行 WAL checkpoint。
func (s *Service) autoSaveLoop(ctx context.Context, interval time.Duration) {
	defer s.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// goroutine 里未捕获的 panic 会直接终止整个进程，
			// 而这里跑的是后台维护任务，不该因为一次异常把 bot 带崩。
			if err := runSafely("自动保存", func() error { return s.AutoSave(ctx) }); err != nil {
				log.Warnf("自动保存失败: %v", err)
			}
		}
	}
}

// maintenanceLoop 定期执行维护任务。
func (s *Service) maintenanceLoop(ctx context.Context, interval time.Duration) {
	defer s.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := runSafely("记忆维护", func() error { return s.RunMaintenance(ctx) }); err != nil {
				log.Warnf("维护任务失败: %v", err)
			}
		}
	}
}

// runSafely 执行一段可能 panic 的后台任务，把 panic 转成错误。
func runSafely(what string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s panic: %v", what, r)
		}
	}()
	return fn()
}

// AutoSave 执行 SQLite WAL checkpoint，将内存页刷回磁盘。
func (s *Service) AutoSave(ctx context.Context) error {
	if s.kernel.Metadata() == nil {
		return nil
	}
	db := s.kernel.Metadata().DB()
	if db == nil {
		return nil
	}
	if err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
		return fmt.Errorf("WAL checkpoint 失败: %w", err)
	}
	log.Debug("记忆自动保存完成")
	return nil
}

// RunMaintenance 执行维护任务。
//
// 对应 Python 版 memory_maintenance_service.py：
//   - 回填缺失向量；
//   - 清理过期软删除段落；
//   - 记录维护时间。
func (s *Service) RunMaintenance(ctx context.Context) error {
	s.mu.Lock()
	s.lastMaintenance = time.Now()
	s.mu.Unlock()

	// 回填缺失向量（仅当 embedding 可用）
	if s.kernel.Embedding() != nil {
		paragraphs, _, err := s.kernel.ListParagraphs(0, 1000)
		if err != nil {
			return fmt.Errorf("列出段落失败: %w", err)
		}
		missing := 0
		for _, p := range paragraphs {
			if p.IsDeleted != 0 {
				continue
			}
			if !s.kernel.Pools().Paragraph.Contains(p.Hash) {
				missing++
			}
		}
		if missing > 0 {
			log.Infof("维护: 发现 %d 条段落缺少向量，开始重建", missing)
			if err := s.kernel.RebuildVectors(ctx); err != nil {
				return fmt.Errorf("重建向量失败: %w", err)
			}
		}
	}

	log.Debug("记忆维护任务完成")
	return nil
}

// LastMaintenance 返回上次维护时间。
func (s *Service) LastMaintenance() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastMaintenance
}

// Kernel 返回内部内核。
func (s *Service) Kernel() *kernel.Kernel { return s.kernel }
