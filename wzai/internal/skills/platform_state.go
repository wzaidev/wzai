package skills

// 本文件实现平台（操作系统）过滤与禁用状态持久化。
//
// 对应 skill_utils.py 的 skill_matches_platform_list / get_disabled_skill_names。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// platformAliases 把 frontmatter 里的平台名映射到 runtime.GOOS。
//
// Hermes 用 sys.platform（darwin/linux/win32），这里统一成 Go 的 GOOS。
var platformAliases = map[string]string{
	"macos":   "darwin",
	"mac":     "darwin",
	"osx":     "darwin",
	"darwin":  "darwin",
	"macosx":  "darwin",
	"linux":   "linux",
	"windows": "windows",
	"win32":   "windows",
	"win":     "windows",
	"freebsd": "freebsd",
	"openbsd": "openbsd",
	"android": "android",
	"ios":     "ios",
}

// CurrentPlatform 返回当前平台的规范名（linux / darwin / windows …）。
func CurrentPlatform() string {
	return runtime.GOOS
}

// matchesPlatform 判断技能声明的平台列表是否与当前平台兼容；空列表表示全平台。
func matchesPlatform(platforms []string) bool {
	return matchesPlatformList(platforms, runtime.GOOS)
}

// matchesPlatformList 是可测试的平台匹配实现。
func matchesPlatformList(platforms []string, goos string) bool {
	if len(platforms) == 0 {
		return true
	}
	goos = strings.ToLower(strings.TrimSpace(goos))
	for _, platform := range platforms {
		normalized := strings.ToLower(strings.TrimSpace(platform))
		if normalized == "" {
			continue
		}
		if mapped, ok := platformAliases[normalized]; ok {
			normalized = mapped
		}
		if normalized == goos || strings.HasPrefix(goos, normalized) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 状态文件
// ---------------------------------------------------------------------------

// stateFile 是 <实例>/data/skills_state.json 的结构。
type stateFile struct {
	// Disabled 是禁用技能名列表（与 Hermes 的 skills.disabled 语义一致）。
	Disabled []string `json:"disabled"`
	// Usage 按技能名记录使用次数与最近使用时间。
	Usage map[string]Usage `json:"usage,omitempty"`
}

// isDisabled 判断技能名是否在禁用集合中（大小写不敏感）。
func (st *stateFile) isDisabled(name string) bool {
	if st == nil || len(st.Disabled) == 0 {
		return false
	}
	for _, d := range st.Disabled {
		if strings.EqualFold(strings.TrimSpace(d), name) {
			return true
		}
	}
	return false
}

// setDisabledLocked 在内存中更新禁用集合。
func (st *stateFile) setDisabled(name string, disabled bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	out := make([]string, 0, len(st.Disabled)+1)
	for _, d := range st.Disabled {
		if strings.EqualFold(strings.TrimSpace(d), name) {
			continue
		}
		out = append(out, d)
	}
	if disabled {
		out = append(out, name)
	}
	st.Disabled = out
}

// snapshotState 返回状态副本（必要时从磁盘加载）。
func (s *Service) snapshotState() *stateFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneState(s.loadStateLocked())
}

// loadStateLocked 加载状态（调用方必须持有 s.mu）。
func (s *Service) loadStateLocked() *stateFile {
	if s.state != nil {
		return s.state
	}
	s.state = &stateFile{Usage: map[string]Usage{}}
	if s.statePath == "" {
		return s.state
	}
	data, err := os.ReadFile(s.statePath)
	if err != nil {
		return s.state
	}
	var parsed stateFile
	if err := json.Unmarshal(data, &parsed); err != nil {
		// 状态文件损坏时按空状态处理，不阻塞技能读取。
		return s.state
	}
	if parsed.Usage == nil {
		parsed.Usage = map[string]Usage{}
	}
	s.state = &parsed
	return s.state
}

// saveStateLocked 持久化状态（调用方必须持有 s.mu）。
func (s *Service) saveStateLocked(st *stateFile) error {
	if s.statePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.statePath), 0o755); err != nil {
		return fmt.Errorf("创建技能状态目录失败: %w", err)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化技能状态失败: %w", err)
	}
	// 与 SKILL.md 走同一条原子写路径：同目录下的唯一临时文件 + rename 覆盖，
	// 读者要么看到旧的完整状态、要么看到新的完整状态，不会读到半截 JSON。
	// 用唯一临时名（而不是固定的 statePath+".tmp"）还能避免两个服务实例
	// 同时写同一个状态文件时互相覆盖临时文件。
	if err := writeFileAtomic(s.statePath, data, 0o644); err != nil {
		return fmt.Errorf("写入技能状态失败: %w", err)
	}
	return nil
}

// setDisabled 设置技能的禁用状态并持久化。
func (s *Service) setDisabled(name string, disabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.loadStateLocked()
	if st == nil {
		st = &stateFile{Usage: map[string]Usage{}}
		s.state = st
	}
	st.setDisabled(name, disabled)
	return s.saveStateLocked(st)
}

// removeState 删除技能的状态记录（删除技能时调用）。
func (s *Service) removeState(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.loadStateLocked()
	if st == nil {
		return
	}
	st.setDisabled(name, false)
	for key := range st.Usage {
		if strings.EqualFold(key, name) {
			delete(st.Usage, key)
		}
	}
	_ = s.saveStateLocked(st)
}

// cloneState 深拷贝状态，避免调用方在锁外读到并发写。
func cloneState(st *stateFile) *stateFile {
	if st == nil {
		return &stateFile{Usage: map[string]Usage{}}
	}
	out := &stateFile{
		Disabled: append([]string(nil), st.Disabled...),
		Usage:    make(map[string]Usage, len(st.Usage)),
	}
	for k, v := range st.Usage {
		out.Usage[k] = v
	}
	return out
}

// stateTimestamp 把时间格式化为 RFC3339（空时间返回空串）。
func stateTimestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}
