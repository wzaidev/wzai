// 本文件实现配置文件热重载监视器。
//
// 对应 Python 版：
//   - src/config/file_watcher.py（FileWatcher：watchfiles awatch + debounce_ms）；
//   - src/config/config.py ConfigManager.start_file_watcher / stop_file_watcher
//     （debounce 600ms、回调超时 10s、连续失败进入冷却）。
//
// Go 版按移植规格使用 github.com/fsnotify/fsnotify，默认防抖 500ms；
// Python 的“回调失败冷却 / 统计”简化为日志告警 + 连续失败计数。
package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/maibot/maibot/internal/common/logger"
)

// 热重载监视参数（对应 Python FileWatcher 的默认值）。
const (
	// WatchDebounce 是同一批写入的合并窗口（规格要求 500ms）。
	WatchDebounce = 500 * time.Millisecond
	// watchFailureThreshold 是进入冷却前的连续失败次数
	//（对应 Python callback_failure_threshold=3）。
	watchFailureThreshold = 3
	// watchCooldown 是连续失败后的冷却时长
	//（对应 Python callback_cooldown_s=30，这里缩短以免长时间失去热重载）。
	watchCooldown = 10 * time.Second
)

// Watch 监视 bot_config.toml 与 model_config.toml 并在变更后自动重载。
//
// 行为约定：
//   - 防抖 WatchDebounce 内的多次事件合并为一次重载；
//   - 主配置变更走 Reload()（触发 OnReload 监听器），模型配置变更走
//     ReloadModelConfig()（触发 OnModelReload 监听器）；
//   - 兼容编辑器原子替换：同时关注 Create / Write / Rename，文件被重建时
//     重新把路径加入监视；
//   - 解析或校验失败时保留旧配置并记录错误（对应 Python reload_config 捕获异常）；
//   - ctx 取消后协程立即退出；重复调用幂等。
//
// 对应 Python：config_manager.start_file_watcher。
func (m *Manager) Watch(ctx context.Context) error {
	if m == nil {
		return errors.New("配置管理器为空")
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("创建配置文件监视器失败: %w", err)
	}

	m.mu.Lock()
	if m.watching {
		m.mu.Unlock()
		_ = watcher.Close()
		return nil
	}
	m.watchGen++
	generation := m.watchGen
	m.watching = true
	botPath, modelPath := m.botPath, m.modelPath
	m.mu.Unlock()

	// 两个配置文件通常同目录，目录只登记一次，避免重复事件。
	seen := map[string]struct{}{}
	for _, path := range []string{botPath, modelPath} {
		dir := filepath.Dir(filepath.Clean(path))
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		if err := addWatchPath(watcher, path); err != nil {
			m.mu.Lock()
			m.watching = false
			m.mu.Unlock()
			_ = watcher.Close()
			return err
		}
	}

	go m.watchLoop(ctx, watcher, botPath, modelPath, generation)
	log := logger.Get("config_watcher")
	log.Infof("配置文件监视器已启动: %s, %s", botPath, modelPath)
	return nil
}

// addWatchPath 只监视配置文件所在目录（对应 Python FileWatcher 对父目录的监听）：
// 多数编辑器写临时文件再改名替换，单文件监听会因 inode 变化而丢失事件；
// 目录缺失时先创建，保证 Watch 在未初始化实例上也能工作。
//
// 事件再按文件名过滤到具体配置文件，因此同目录的无关文件不会触发热重载。
func addWatchPath(watcher *fsnotify.Watcher, path string) error {
	dir := filepath.Dir(filepath.Clean(path))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建配置目录失败: %w", err)
	}
	if err := watcher.Add(dir); err != nil {
		return fmt.Errorf("监视配置目录失败: %w", err)
	}
	return nil
}

// watchLoop 消费文件事件并按防抖窗口触发重载。
//
// generation 用于避免“旧循环退出时把新循环的 watching 标记抹掉”。
func (m *Manager) watchLoop(ctx context.Context, watcher *fsnotify.Watcher, botPath, modelPath string, generation uint64) {
	log := logger.Get("config_watcher")
	defer func() {
		_ = watcher.Close()
		m.mu.Lock()
		if m.watchGen == generation {
			m.watching = false
		}
		m.mu.Unlock()
		log.Info("配置文件监视器已停止")
	}()

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	var (
		botDirty   bool
		modelDirty bool
	)
	failures := 0
	var cooldownUntil time.Time

	for {
		select {
		case <-ctx.Done():
			return

		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if !interestingEvent(event) {
				continue
			}
			switch filepath.Clean(event.Name) {
			case filepath.Clean(botPath):
				botDirty = true
			case filepath.Clean(modelPath):
				modelDirty = true
			default:
				// 目录事件里出现配置文件名的改名（原子替换常见）。
				if sameBase(event.Name, botPath) {
					botDirty = true
				} else if sameBase(event.Name, modelPath) {
					modelDirty = true
				} else {
					continue
				}
			}
			// 配置文件被删除重建（原子替换）时重新登记，保证后续写入继续可见。
			// 只登记我们自己关心的文件，避免把编辑器临时文件也纳入监视。
			if event.Op&(fsnotify.Create|fsnotify.Rename) != 0 &&
				(sameBase(event.Name, botPath) || sameBase(event.Name, modelPath)) {
				// 登记失败必须记日志：登记不上意味着这个文件后续的变更
				// **再也看不见**，热重载会静默失效。
				if err := addWatchPath(watcher, event.Name); err != nil {
					log.Warnf("重新登记配置文件监视失败（%s 的后续变更将不可见）: %v", event.Name, err)
				}
			}

			// 启动/重置防抖窗口。
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(WatchDebounce)

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Warnf("配置文件监视器错误: %v", err)

		case <-timer.C:
			if time.Now().Before(cooldownUntil) {
				log.Warnf("配置热重载连续失败处于冷却期，跳过本次变更（%s 后恢复）",
					time.Until(cooldownUntil).Round(time.Second))
				botDirty, modelDirty = false, false
				continue
			}
			wantedBot, wantedModel := botDirty, modelDirty
			botDirty, modelDirty = false, false

			changed := false
			if wantedBot {
				if _, err := m.Reload(); err != nil {
					log.Errorf("配置热重载失败: %v", err)
					failures++
				} else {
					// 与 Python config.file_change_detected / hot_reload_completed 对应。
					log.Info("检测到配置文件变更，触发热重载")
					failures = 0
					changed = true
				}
			}
			if wantedModel {
				if _, err := m.ReloadModelConfig(); err != nil {
					log.Errorf("模型配置热重载失败: %v", err)
					failures++
				} else {
					log.Info("检测到模型配置变更，触发热重载")
					failures = 0
					changed = true
				}
			}
			if changed {
				log.Info("配置热重载完成")
			}
			if failures >= watchFailureThreshold {
				cooldownUntil = time.Now().Add(watchCooldown)
				failures = 0
				log.Warnf("配置热重载连续失败 %d 次，进入 %s 冷却", watchFailureThreshold, watchCooldown)
			}
		}
	}
}

// interestingEvent 过滤掉与内容无关的事件（Chmod 等）。
func interestingEvent(event fsnotify.Event) bool {
	return event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) != 0
}

// sameBase 比较文件名（目录事件里的路径可能不等同配置绝对路径）。
func sameBase(a, b string) bool {
	nameA := filepath.Base(filepath.Clean(a))
	nameB := filepath.Base(filepath.Clean(b))
	if nameA != nameB {
		return false
	}
	// 目录监听会收到同目录下其它文件事件，用目录相同进一步确认。
	return filepath.Dir(filepath.Clean(a)) == filepath.Dir(filepath.Clean(b))
}
