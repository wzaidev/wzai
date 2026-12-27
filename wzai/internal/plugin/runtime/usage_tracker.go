// Package runtime 按实际运行区间累计插件使用时长。
//
// 对应 Python 版 plugin_runtime/usage_tracker.py：
// 持久化文件不保存跨进程的计时起点；只结算离开运行集合的插件。
package runtime

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// usageFileFormatVersion 对应 Python 版 {"version": 1, "usage_seconds": {...}}。
const usageFileFormatVersion = 1

// PluginUsageTracker 记录每个插件的累计使用秒数。
type PluginUsageTracker struct {
	mu          sync.Mutex
	path        string
	totals      map[string]float64
	activeSince map[string]float64
	clock       func() time.Time
}

// NewPluginUsageTracker 创建使用时长记录器。
func NewPluginUsageTracker(path string) *PluginUsageTracker {
	return &PluginUsageTracker{
		path:        path,
		totals:      map[string]float64{},
		activeSince: map[string]float64{},
		clock:       time.Now,
	}
}

// SetClock 替换单调时钟（测试用）。
func (t *PluginUsageTracker) SetClock(fn func() time.Time) { t.clock = fn }

// Load 从磁盘读取累计使用时长。
func (t *PluginUsageTracker) Load() error {
	raw, err := os.ReadFile(t.path)
	if err != nil {
		if os.IsNotExist(err) {
			t.mu.Lock()
			t.totals = map[string]float64{}
			t.activeSince = map[string]float64{}
			t.mu.Unlock()
			return nil
		}
		return fmt.Errorf("读取插件使用时长记录失败: %w", err)
	}
	var payload struct {
		Version      int                `json:"version"`
		UsageSeconds map[string]float64 `json:"usage_seconds"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("插件使用时长记录格式错误: %s: %w", t.path, err)
	}
	if payload.Version != usageFileFormatVersion || payload.UsageSeconds == nil {
		return fmt.Errorf("插件使用时长记录格式错误: %s", t.path)
	}
	totals := map[string]float64{}
	for pluginID, seconds := range payload.UsageSeconds {
		if pluginID == "" || seconds < 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
			return fmt.Errorf("插件 %q 的累计使用时长无效: %s", pluginID, t.path)
		}
		totals[pluginID] = seconds
	}
	t.mu.Lock()
	t.totals = totals
	t.activeSince = map[string]float64{}
	t.mu.Unlock()
	return nil
}

// Reconcile 只结算离开运行集合的插件；重复通知不会重置仍在运行的起点。
func (t *PluginUsageTracker) Reconcile(activePluginIDs []string) {
	now := float64(t.clock().UnixNano()) / 1e9
	active := map[string]bool{}
	for _, id := range activePluginIDs {
		active[id] = true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for pluginID, startedAt := range t.activeSince {
		if !active[pluginID] {
			t.totals[pluginID] = t.totals[pluginID] + now - startedAt
			delete(t.activeSince, pluginID)
		}
	}
	for pluginID := range active {
		if _, ok := t.activeSince[pluginID]; !ok {
			t.activeSince[pluginID] = now
		}
	}
}

// Snapshot 返回含运行中区间的累计秒数快照。
func (t *PluginUsageTracker) Snapshot() map[string]float64 {
	now := float64(t.clock().UnixNano()) / 1e9
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]float64{}
	for id, v := range t.totals {
		out[id] = v
	}
	for id, startedAt := range t.activeSince {
		out[id] = out[id] + now - startedAt
	}
	return out
}

// Save 原子写盘：先写临时文件再替换。
func (t *PluginUsageTracker) Save() error {
	t.mu.Lock()
	snapshot := SnapshotLocked(t)
	t.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
		return fmt.Errorf("创建插件使用时长目录失败: %w", err)
	}
	data, err := json.Marshal(map[string]any{"version": usageFileFormatVersion, "usage_seconds": snapshot})
	if err != nil {
		return fmt.Errorf("序列化插件使用时长失败: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(t.path), filepath.Base(t.path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, t.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("替换使用时长文件失败: %w", err)
	}
	return nil
}

// SnapshotLocked 在已持锁状态下取快照（内部辅助）。
func SnapshotLocked(t *PluginUsageTracker) map[string]float64 {
	now := float64(t.clock().UnixNano()) / 1e9
	out := map[string]float64{}
	for id, v := range t.totals {
		out[id] = v
	}
	for id, startedAt := range t.activeSince {
		out[id] = out[id] + now - startedAt
	}
	return out
}
