package wzai

import (
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/wzai/wzai/core"
)

// frameworkConfigSnapshot 在锁内拷贝配置字段。
//
// 热重载（reloadFrameworkConfig）会在 r.mu 下**改写**这些字段，
// 而读取方（命令前缀闭包、去重开关、状态输出、WebUI 桥接）散布在各处 ——
// 不持锁读就是**数据竞争**：任何一次写配置文件的动作
// （例如 rt.ConfigureAdapter → SaveConfig）触发 fsnotify 热重载时，
// 都会与命令派发并发读写同一字段，-race 直接报 WARNING: DATA RACE。
//
// 拷贝是浅拷贝：热重载是**整体替换**切片（`r.cfg.Owners = fresh.Owners`），
// 而不是原地修改，所以旧切片保持不可变，浅拷贝是安全的。
func (r *Runtime) frameworkConfigSnapshot() core.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	return *r.cfg
}

// prefix 返回当前命令前缀（热重载会改它，必须持锁读）。
func (r *Runtime) prefix() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg.Prefix
}

// dedupEnabled 返回当前去重开关（热重载会改它，必须持锁读）。
func (r *Runtime) dedupEnabled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg.Dedup
}

// watchConfig hot-reloads framework-level config (prefix/owners/admins/log_level/
// dedup) when wzai.yaml changes. Plugin and adapter configs are handled by the
// config service and ConfigureAdapter respectively.
func (r *Runtime) watchConfig() {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		r.logger.Warn("config watcher unavailable", "err", err)
		return
	}
	path := r.cfgPath
	dir := filepath.Dir(path)
	if err := w.Add(dir); err != nil {
		r.logger.Warn("config watcher failed", "dir", dir, "err", err)
		_ = w.Close()
		return
	}
	stop := make(chan struct{})
	r.addStopHook(func() {
		close(stop)
		_ = w.Close()
	})

	var debounce time.Time
	for {
		select {
		case <-stop:
			return
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			if ev.Name != path {
				continue
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
				continue
			}
			now := time.Now()
			if now.Sub(debounce) < 300*time.Millisecond {
				continue
			}
			debounce = now
			// Give editors a moment to finish the atomic rename/write.
			time.Sleep(80 * time.Millisecond)
			r.reloadFrameworkConfig()
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			r.logger.Debug("config watcher error", "err", err)
		}
	}
}

// reloadFrameworkConfig re-reads the yaml and applies live-reloadable fields.
func (r *Runtime) reloadFrameworkConfig() {
	fresh, err := LoadConfig(r.cwd)
	if err != nil {
		r.logger.Warn("config reload failed", "err", err)
		return
	}
	r.mu.Lock()
	r.cfg.Prefix = fresh.Prefix
	r.cfg.Owners = fresh.Owners
	r.cfg.Admins = fresh.Admins
	r.cfg.LogLevel = fresh.LogLevel
	r.cfg.Dedup = fresh.Dedup
	r.mu.Unlock()
	r.perm.SetOwners(fresh.Owners)
	r.perm.SetAdmins(fresh.Admins)
	r.SetLogLevel(fresh.LogLevel)
	r.logger.Info("framework config reloaded", "prefix", fresh.Prefix,
		"owners", len(fresh.Owners), "admins", len(fresh.Admins), "dedup", fresh.Dedup)
}

// ConfigReload forces a manual framework config reload.
func (r *Runtime) ConfigReload() { r.reloadFrameworkConfig() }
