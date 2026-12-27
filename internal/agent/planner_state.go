// 本文件对应 Python 版 src/agent/planner_state.py：
// 按真实聊天流持久化 ACP 会话身份、已同步内容与在途标记。
//
// 状态文件位于 data/agent/planner/<sha256(session_id)>.json；
// 哈希仅作安全文件名，归属仍使用调用方传入的真实聊天流 ID。

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/paths"
)

var (
	plannerActiveMu    sync.Mutex
	plannerActiveTasks = map[string]func(){}
	plannerPathLocks   sync.Map // map[string]*sync.Mutex
)

func plannerPathMutex(path string) *sync.Mutex {
	if existing, ok := plannerPathLocks.Load(path); ok {
		return existing.(*sync.Mutex)
	}
	created := &sync.Mutex{}
	actual, _ := plannerPathLocks.LoadOrStore(path, created)
	return actual.(*sync.Mutex)
}

// Lock 获取跨实例共享的状态路径锁（对应 Python PlannerState.lock）。
func (s *PlannerState) Lock() {
	plannerPathMutex(s.Path).Lock()
}

// Unlock 释放状态路径锁。
func (s *PlannerState) Unlock() {
	plannerPathMutex(s.Path).Unlock()
}

// MaxPlannerSeenKeys 与 Python planner_state._MAX_SEEN_KEYS 一致。
const MaxPlannerSeenKeys = 4096

// BoundPlannerSeen 将 seen 计数表限制在 MaxPlannerSeenKeys 条以内。
func BoundPlannerSeen(seen map[string]int) map[string]int {
	if len(seen) <= MaxPlannerSeenKeys {
		out := make(map[string]int, len(seen))
		for k, v := range seen {
			out[k] = v
		}
		return out
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	keep := keys[len(keys)-MaxPlannerSeenKeys:]
	out := make(map[string]int, MaxPlannerSeenKeys)
	for _, key := range keep {
		out[key] = seen[key]
	}
	return out
}

// PlannerStateData 是持久化的 Planner 状态。
type PlannerStateData struct {
	ChatID     string         `json:"chat_id"`
	Seen       map[string]int `json:"seen"`
	Policy     string         `json:"policy"`
	Pending    bool           `json:"pending"`
	System     []string       `json:"system,omitempty"`
	Transient  map[string]int `json:"transient,omitempty"`
	SessionID  string         `json:"session_id,omitempty"`
	Identity   map[string]any `json:"identity,omitempty"`
	StopReason string         `json:"stop_reason,omitempty"`
}

// PlannerState 是单个聊天流的持久状态。
type PlannerState struct {
	Path      string
	SessionID string

	mu   sync.Mutex
	Data PlannerStateData
}

// NewPlannerState 使用默认目录创建状态。
func NewPlannerState(sessionID string) *PlannerState {
	return NewPlannerStateAt(filepath.Join(paths.Data("agent"), "planner"), sessionID)
}

// NewPlannerStateAt 使用指定目录创建状态（便于测试与多实例隔离）。
func NewPlannerStateAt(root, sessionID string) *PlannerState {
	name := hashString(sessionID) + ".json"
	return &PlannerState{
		Path:      filepath.Join(root, name),
		SessionID: sessionID,
		Data:      defaultPlannerState(sessionID),
	}
}

func defaultPlannerState(sessionID string) PlannerStateData {
	return PlannerStateData{
		ChatID:  sessionID,
		Seen:    map[string]int{},
		Pending: false,
	}
}

// Load 读取状态；文件不存在时返回默认值。
func (s *PlannerState) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.Path)
	if err != nil {
		if os.IsNotExist(err) {
			s.Data = defaultPlannerState(s.SessionID)
			return nil
		}
		return fmt.Errorf("读取外接 Planner 状态失败: %w", err)
	}
	var state PlannerStateData
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("解析外接 Planner 状态失败: %w", err)
	}
	if state.ChatID != s.SessionID {
		return errors.New("外接会话归属不匹配")
	}
	if state.Seen == nil {
		state.Seen = map[string]int{}
	} else {
		state.Seen = BoundPlannerSeen(state.Seen)
	}
	s.Data = state
	return nil
}

// Bind 登记当前状态对应的活动任务取消函数（对应 Python PlannerState.bind）。
//
// Go 版不使用 asyncio.Task，调用方传入任务 context 的 cancel；未提供时返回错误。
func (s *PlannerState) Bind(cancel func()) error {
	if cancel == nil {
		return errors.New("外接 Planner 状态必须在任务中绑定")
	}
	plannerActiveMu.Lock()
	plannerActiveTasks[s.Path] = cancel
	plannerActiveMu.Unlock()
	return nil
}

// Unbind 解除当前状态的活动任务登记（对应 Python PlannerState.unbind）。
func (s *PlannerState) Unbind() {
	plannerActiveMu.Lock()
	delete(plannerActiveTasks, s.Path)
	plannerActiveMu.Unlock()
}

// Save 原子写入状态。
func (s *PlannerState) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

// Snapshot 返回状态快照（深拷贝）。
//
// 调用方通过它读取状态，避免直接访问 Data 字段与内部锁脱节造成数据竞争。
func (s *PlannerState) Snapshot() PlannerStateData {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dataSnapshotLocked()
}

// dataSnapshotLocked 在持锁状态下生成状态副本。
func (s *PlannerState) dataSnapshotLocked() PlannerStateData {
	out := s.Data
	if s.Data.Seen != nil {
		out.Seen = make(map[string]int, len(s.Data.Seen))
		for key, value := range s.Data.Seen {
			out.Seen[key] = value
		}
	}
	if s.Data.Transient != nil {
		out.Transient = make(map[string]int, len(s.Data.Transient))
		for key, value := range s.Data.Transient {
			out.Transient[key] = value
		}
	}
	if s.Data.System != nil {
		out.System = append([]string(nil), s.Data.System...)
	}
	return out
}

// ApplyAndSave 在锁内修改状态并原子写盘。
//
// 用于“先改内存再落盘”的原子更新，避免外部直接改 Data 字段造成数据竞争。
func (s *PlannerState) ApplyAndSave(fn func(data *PlannerStateData)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn != nil {
		fn(&s.Data)
	}
	return s.saveLocked()
}

func (s *PlannerState) saveLocked() error {
	if s.Data.ChatID == "" {
		s.Data.ChatID = s.SessionID
	}
	if s.Data.ChatID != s.SessionID {
		return errors.New("外接会话归属不匹配")
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return fmt.Errorf("创建外接 Planner 目录失败: %w", err)
	}
	data, err := json.MarshalIndent(s.Data, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化外接 Planner 状态失败: %w", err)
	}
	temp := s.Path + ".tmp"
	if err := os.WriteFile(temp, data, 0o644); err != nil {
		return fmt.Errorf("写入外接 Planner 状态失败: %w", err)
	}
	if err := os.Rename(temp, s.Path); err != nil {
		return fmt.Errorf("替换外接 Planner 状态失败: %w", err)
	}
	return nil
}

// Reset 删除状态文件，保留外部历史供人工查看。
func (s *PlannerState) Reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Data = defaultPlannerState(s.SessionID)
	if err := os.Remove(s.Path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除外接 Planner 状态失败: %w", err)
	}
	return nil
}

func resetPlannerState(state *PlannerState) error {
	plannerActiveMu.Lock()
	cancel := plannerActiveTasks[state.Path]
	delete(plannerActiveTasks, state.Path)
	plannerActiveMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return state.Reset()
}

// ResetPlannerSession 取消活动任务并删除指定聊天流的状态文件（对应 reset_planner_session）。
func ResetPlannerSession(sessionID string) error {
	return resetPlannerState(NewPlannerState(sessionID))
}

// ContentKeyForPlannerItem 计算单条 Planner 内容指纹（可选携带稳定 history_id）。
func ContentKeyForPlannerItem(item PlannerItem, includeHistoryID bool) string {
	payload := contentKeyPayload{Role: item.Role, Parts: item.Parts}
	if includeHistoryID {
		payload.HistoryID = item.ItemID
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return hashString(string(raw))
}

// SelectDeltaV15 是 v1.5 select_delta 的完整返回：
// (delta, updatedSeen, systemKeys, transientCounts)。
func SelectDeltaV15(
	items []PlannerItem,
	seen map[string]int,
	previousSystem []string,
	historyIDs []string,
	previousTransient map[string]int,
) (delta []PlannerItem, updated map[string]int, systemKeys []string, transientCounts map[string]int) {
	stable := make(map[string]struct{}, len(historyIDs))
	for _, id := range historyIDs {
		stable[id] = struct{}{}
	}
	updated = BoundPlannerSeen(seen)
	if updated == nil {
		updated = map[string]int{}
	}
	keys := make([]string, 0, len(items))
	currentSystem := make([]string, 0)
	systemKeys = make([]string, 0)
	transientCounts = map[string]int{}
	itemHistory := make([]bool, len(items))
	for i, item := range items {
		_, isHistory := stable[item.ItemID]
		itemHistory[i] = isHistory
		key := ContentKeyForPlannerItem(item, isHistory)
		keys = append(keys, key)
		if item.Role == llm.RoleSystem {
			currentSystem = append(currentSystem, key)
			if isHistory {
				systemKeys = append(systemKeys, ContentKeyForPlannerItem(item, false))
			} else {
				systemKeys = append(systemKeys, key)
			}
		}
		if !isHistory {
			transientCounts[key]++
		}
	}
	systemChanged := len(currentSystem) != len(previousSystem)
	if !systemChanged {
		for i := range currentSystem {
			if currentSystem[i] != previousSystem[i] {
				systemChanged = true
				break
			}
		}
	}
	counts := map[string]int{}
	delta = make([]PlannerItem, 0, len(items))
	for i, item := range items {
		key := keys[i]
		counts[key]++
		known := seen
		if !itemHistory[i] && previousTransient != nil {
			known = previousTransient
		}
		if counts[key] > known[key] || (systemChanged && item.Role == llm.RoleSystem) {
			delta = append(delta, item)
		}
		if counts[key] > updated[key] {
			updated[key] = counts[key]
		}
	}
	updated = BoundPlannerSeen(updated)
	return delta, updated, systemKeys, transientCounts
}

// hashString 返回 SHA256 十六进制摘要。
func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
