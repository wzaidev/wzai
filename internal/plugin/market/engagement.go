// Package market 的本地互动统计。
//
// 对应 Python 版 src/plugin_market/engagement.py 的统计口径：
// Go 版没有远端市场服务，因此把安装次数、点赞等互动落到本地 JSON，
// 供 Stats / 详情页展示。写入使用原子替换，避免并发写坏文件。
package market

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

const engagementFileVersion = 1

// PluginEngagement 是单个插件的本地互动统计。
type PluginEngagement struct {
	PluginID        string `json:"plugin_id"`
	Installs        int    `json:"installs"`
	LastInstalledAt string `json:"last_installed_at,omitempty"`
}

// engagementFile 是磁盘上的统计文件结构。
type engagementFile struct {
	Version int                         `json:"version"`
	Plugins map[string]PluginEngagement `json:"plugins"`
}

// EngagementStore 是本地互动统计存储。
// 对应 Python 版 engagement 中按 plugin_id 记录的下载 / 安装计数。
type EngagementStore struct {
	mu      sync.Mutex
	path    string
	plugins map[string]PluginEngagement
	now     func() time.Time
}

// NewEngagementStore 打开（必要时创建）本地统计文件。
func NewEngagementStore(path string) (*EngagementStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("互动统计文件路径不能为空")
	}
	store := &EngagementStore{
		path:    path,
		plugins: map[string]PluginEngagement{},
		now:     time.Now,
	}
	if err := store.load(); err != nil {
		return nil, err
	}
	return store, nil
}

// SetClock 替换时间源（测试用）。
func (s *EngagementStore) SetClock(fn func() time.Time) {
	if fn == nil {
		fn = time.Now
	}
	s.mu.Lock()
	s.now = fn
	s.mu.Unlock()
}

// RecordInstall 记录一次安装并返回累计安装次数。
func (s *EngagementStore) RecordInstall(pluginID string) (int, error) {
	id := strings.TrimSpace(pluginID)
	if id == "" {
		return 0, ErrBadRequest("plugin_id 不能为空")
	}
	if len([]rune(id)) > 200 {
		return 0, ErrBadRequest("plugin_id 长度不能超过 200")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.plugins[id]
	entry.PluginID = id
	entry.Installs++
	entry.LastInstalledAt = s.now().UTC().Format(time.RFC3339)
	s.plugins[id] = entry
	if err := s.saveLocked(); err != nil {
		return 0, err
	}
	return entry.Installs, nil
}

// Count 返回单个插件的累计安装次数。
func (s *EngagementStore) Count(pluginID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.plugins[strings.TrimSpace(pluginID)].Installs
}

// Snapshot 返回统计快照（副本）。
func (s *EngagementStore) Snapshot() map[string]PluginEngagement {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]PluginEngagement, len(s.plugins))
	for id, entry := range s.plugins {
		out[id] = entry
	}
	return out
}

// Total 返回所有插件的累计安装次数。
func (s *EngagementStore) Total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, entry := range s.plugins {
		total += entry.Installs
	}
	return total
}

// load 从磁盘恢复统计；文件不存在时保持空状态。
func (s *EngagementStore) load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取插件互动统计失败: %w", err)
	}
	var payload engagementFile
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("插件互动统计格式错误: %s: %w", s.path, err)
	}
	if payload.Version != engagementFileVersion {
		return fmt.Errorf("插件互动统计版本不支持: %d", payload.Version)
	}
	if payload.Plugins == nil {
		payload.Plugins = map[string]PluginEngagement{}
	}
	for id, entry := range payload.Plugins {
		if strings.TrimSpace(id) == "" || entry.Installs < 0 {
			return fmt.Errorf("插件互动统计包含非法条目: %q", id)
		}
		entry.PluginID = id
		payload.Plugins[id] = entry
	}
	s.plugins = payload.Plugins
	return nil
}

// saveLocked 原子写盘；调用方必须持有锁。
func (s *EngagementStore) saveLocked() error {
	payload := engagementFile{Version: engagementFileVersion, Plugins: s.plugins}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化插件互动统计失败: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomic(s.path, data, 0o644); err != nil {
		return fmt.Errorf("写入插件互动统计失败: %w", err)
	}
	return nil
}
