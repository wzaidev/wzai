// Package async 提供可取消的后台任务管理，对应 Python 版 src/manager/async_task_manager.py。
package async

import (
	"context"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// Task 是可被任务管理器调度的周期任务。
type Task interface {
	// Name 返回任务名，用于日志与去重。
	Name() string
	// Interval 返回执行间隔；<=0 表示只执行一次。
	Interval() time.Duration
	// Run 执行一次任务；应响应 ctx 取消。
	Run(ctx context.Context) error
}

// Manager 管理周期任务的启停。
type Manager struct {
	mu     sync.Mutex
	tasks  map[string]context.CancelFunc
	wg     sync.WaitGroup
	closed bool
	log    *logger.Logger
}

// NewManager 创建任务管理器。
func NewManager() *Manager {
	return &Manager{tasks: make(map[string]context.CancelFunc), log: logger.Get("async_task")}
}

// Add 注册并启动任务；同名任务会被替换。
func (m *Manager) Add(ctx context.Context, task Task) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if cancel, ok := m.tasks[task.Name()]; ok {
		cancel()
		delete(m.tasks, task.Name())
	}
	runCtx, cancel := context.WithCancel(ctx)
	m.tasks[task.Name()] = cancel
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		interval := task.Interval()
		if interval <= 0 {
			if err := task.Run(runCtx); err != nil {
				m.log.Errorf("任务 %s 执行失败: %v", task.Name(), err)
			}
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if err := task.Run(runCtx); err != nil {
					m.log.Errorf("任务 %s 执行失败: %v", task.Name(), err)
				}
			}
		}
	}()
}

// Cancel 取消指定任务。
func (m *Manager) Cancel(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cancel, ok := m.tasks[name]; ok {
		cancel()
		delete(m.tasks, name)
	}
}

// StopAll 取消全部任务并等待退出。
func (m *Manager) StopAll() {
	m.mu.Lock()
	m.closed = true
	for name, cancel := range m.tasks {
		cancel()
		delete(m.tasks, name)
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// Count 返回当前运行中的任务数量。
func (m *Manager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.tasks)
}

// FuncTask 把函数适配为 Task。
type FuncTask struct {
	TaskName string
	Every    time.Duration
	Fn       func(ctx context.Context) error
}

// Name 返回任务名。
func (t FuncTask) Name() string { return t.TaskName }

// Interval 返回执行间隔。
func (t FuncTask) Interval() time.Duration { return t.Every }

// Run 执行任务函数。
func (t FuncTask) Run(ctx context.Context) error { return t.Fn(ctx) }
