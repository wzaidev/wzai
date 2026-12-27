// 本文件对应 Python 版 src/desktop_pet/todos.py：
// 桌宠窗口与 Agent 指令共用的待办存储。
//
// Python 版“完成即删除”；Go 版保留完成状态以支持页面展示，同时提供
// 独立的 Delete 操作，对应 delete_todo 工具。

package desktoppet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Todo 是一条待办。
type Todo struct {
	ID          string   `json:"id"`
	Text        string   `json:"text"`
	CreatedAt   float64  `json:"created_at"`
	Order       int      `json:"order"`
	Completed   bool     `json:"completed"`
	CompletedAt *float64 `json:"completed_at,omitempty"`
	DueAt       *float64 `json:"due_at,omitempty"`
}

// maxTodoTextLength 与 Python 版 1..200 字限制一致。
const maxTodoTextLength = 200

// TodoStore 是线程安全的 JSON 文件待办存储。
type TodoStore struct {
	mu    sync.RWMutex
	path  string
	items []Todo

	clock     func() time.Time
	reminders chan Todo
	fired     map[string]float64
}

// NewTodoStore 从 path 加载待办；文件不存在时创建空列表。
func NewTodoStore(path string) (*TodoStore, error) {
	store := &TodoStore{
		path:      path,
		clock:     time.Now,
		reminders: make(chan Todo, 64),
		fired:     make(map[string]float64),
	}
	if err := store.load(); err != nil {
		return nil, err
	}
	return store, nil
}

// Path 返回存储文件路径。
func (s *TodoStore) Path() string { return s.path }

// SetClock 替换时钟，便于测试到期提醒。
func (s *TodoStore) SetClock(clock func() time.Time) {
	if clock == nil {
		clock = time.Now
	}
	s.mu.Lock()
	s.clock = clock
	s.mu.Unlock()
}

// Reminders 返回到期提醒通道。
func (s *TodoStore) Reminders() <-chan Todo { return s.reminders }

// load 读取 JSON 文件并规范化顺序。
func (s *TodoStore) load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			s.items = nil
			return nil
		}
		return fmt.Errorf("读取桌宠待办失败: %w", err)
	}
	var items []Todo
	if len(data) > 0 {
		if err := json.Unmarshal(data, &items); err != nil {
			return fmt.Errorf("解析桌宠待办失败: %w", err)
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Order == items[j].Order {
			return items[i].CreatedAt < items[j].CreatedAt
		}
		return items[i].Order < items[j].Order
	})
	for i := range items {
		items[i].Order = i
	}
	s.items = items
	return nil
}

// List 返回按顺序排列的待办副本。
func (s *TodoStore) List() []Todo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Todo, len(s.items))
	copy(out, s.items)
	return out
}

// Add 新增待办。
func (s *TodoStore) Add(text string) (Todo, error) {
	return s.AddWithDue(text, nil)
}

// AddWithDue 新增带到期时间的待办。
func (s *TodoStore) AddWithDue(text string, due *time.Time) (Todo, error) {
	text, err := validateTodoText(text)
	if err != nil {
		return Todo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	id, err := randomID()
	if err != nil {
		return Todo{}, err
	}
	item := Todo{
		ID:        id,
		Text:      text,
		CreatedAt: float64(s.clock().UnixNano()) / 1e9,
		Order:     s.nextOrderLocked(),
	}
	if due != nil {
		value := float64(due.UnixNano()) / 1e9
		item.DueAt = &value
	}
	items := append(append([]Todo(nil), s.items...), item)
	if err := s.saveLocked(items); err != nil {
		return Todo{}, err
	}
	return item, nil
}

// Update 修改待办文本。
func (s *TodoStore) Update(id, text string) (Todo, error) {
	text, err := validateTodoText(text)
	if err != nil {
		return Todo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	items := append([]Todo(nil), s.items...)
	for i := range items {
		if items[i].ID == id {
			items[i].Text = text
			// 文本变化后允许再次提醒。
			delete(s.fired, reminderKey(items[i]))
			if err := s.saveLocked(items); err != nil {
				return Todo{}, err
			}
			return items[i], nil
		}
	}
	return Todo{}, errors.New("待办不存在，请重新查询列表")
}

// UpdateDue 修改到期时间；due 为 nil 表示清除。
func (s *TodoStore) UpdateDue(id string, due *time.Time) (Todo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	items := append([]Todo(nil), s.items...)
	for i := range items {
		if items[i].ID != id {
			continue
		}
		if due == nil {
			items[i].DueAt = nil
		} else {
			value := float64(due.UnixNano()) / 1e9
			items[i].DueAt = &value
		}
		delete(s.fired, reminderKey(items[i]))
		if err := s.saveLocked(items); err != nil {
			return Todo{}, err
		}
		return items[i], nil
	}
	return Todo{}, errors.New("待办不存在，请重新查询列表")
}

// Complete 标记待办完成。
func (s *TodoStore) Complete(id string) (Todo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	items := append([]Todo(nil), s.items...)
	for i := range items {
		if items[i].ID != id {
			continue
		}
		if !items[i].Completed {
			now := float64(s.clock().UnixNano()) / 1e9
			items[i].Completed = true
			items[i].CompletedAt = &now
		}
		if err := s.saveLocked(items); err != nil {
			return Todo{}, err
		}
		return items[i], nil
	}
	return Todo{}, errors.New("待办不存在，请重新查询列表")
}

// Uncomplete 取消完成标记。
func (s *TodoStore) Uncomplete(id string) (Todo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	items := append([]Todo(nil), s.items...)
	for i := range items {
		if items[i].ID != id {
			continue
		}
		items[i].Completed = false
		items[i].CompletedAt = nil
		if err := s.saveLocked(items); err != nil {
			return Todo{}, err
		}
		return items[i], nil
	}
	return Todo{}, errors.New("待办不存在，请重新查询列表")
}

// Delete 删除待办并重新编号。
func (s *TodoStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	items := make([]Todo, 0, len(s.items))
	found := false
	for _, item := range s.items {
		if item.ID == id {
			found = true
			continue
		}
		items = append(items, item)
	}
	if !found {
		return errors.New("待办不存在，请重新查询列表")
	}
	normalizeOrder(items)
	return s.saveLocked(items)
}

// Move 把待办移动到指定顺序位置。
func (s *TodoStore) Move(id string, index int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	position := -1
	items := append([]Todo(nil), s.items...)
	for i := range items {
		if items[i].ID == id {
			position = i
			break
		}
	}
	if position < 0 {
		return errors.New("待办不存在，请重新查询列表")
	}
	item := items[position]
	items = append(items[:position], items[position+1:]...)
	if index < 0 {
		index = 0
	}
	if index > len(items) {
		index = len(items)
	}
	items = append(items, Todo{})
	copy(items[index+1:], items[index:])
	items[index] = item
	normalizeOrder(items)
	return s.saveLocked(items)
}

// Due 返回到期且未完成的待办（不修改提醒状态）。
func (s *TodoStore) Due(now time.Time) []Todo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return dueLocked(s.items, now)
}

// CheckReminders 扫描到期待办，把尚未提醒过的项推入 Reminders 通道。
//
// 同一待办在同一到期时间只提醒一次；修改文本或到期时间后会重新提醒。
func (s *TodoStore) CheckReminders(now time.Time) []Todo {
	s.mu.Lock()
	defer s.mu.Unlock()

	due := dueLocked(s.items, now)
	out := make([]Todo, 0, len(due))
	for _, item := range due {
		key := reminderKey(item)
		if _, ok := s.fired[key]; ok {
			continue
		}
		s.fired[key] = *item.DueAt
		out = append(out, item)
		select {
		case s.reminders <- item:
		default:
			// 通道满时丢弃提醒，避免阻塞存储操作。
		}
	}
	return out
}

// StartReminderLoop 启动周期扫描，直到 ctx 取消。
func (s *TodoStore) StartReminderLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.RLock()
			clock := s.clock
			s.mu.RUnlock()
			s.CheckReminders(clock())
		}
	}
}

// nextOrderLocked 返回下一个顺序号。
func (s *TodoStore) nextOrderLocked() int {
	if len(s.items) == 0 {
		return 0
	}
	max := 0
	for _, item := range s.items {
		if item.Order > max {
			max = item.Order
		}
	}
	return max + 1
}

// saveLocked 先写临时文件再替换，写入失败不会改变内存状态。
func (s *TodoStore) saveLocked(items []Todo) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("创建桌宠数据目录失败: %w", err)
	}
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化桌宠待办失败: %w", err)
	}
	temp := s.path + ".tmp"
	if err := os.WriteFile(temp, data, 0o644); err != nil {
		return fmt.Errorf("写入桌宠待办失败: %w", err)
	}
	if err := os.Rename(temp, s.path); err != nil {
		return fmt.Errorf("替换桌宠待办失败: %w", err)
	}
	s.items = items
	return nil
}

func validateTodoText(text string) (string, error) {
	trimmed := text
	// 逐字符计算长度，避免中文被按字节截断。
	runes := []rune(text)
	trimmedRunes := []rune(trimRunes(runes))
	if len(trimmedRunes) < 1 || len(trimmedRunes) > maxTodoTextLength {
		return "", errors.New("待办内容必须为 1 至 200 字")
	}
	trimmed = string(trimmedRunes)
	return trimmed, nil
}

func trimRunes(runes []rune) []rune {
	start, end := 0, len(runes)
	for start < end && isSpaceRune(runes[start]) {
		start++
	}
	for end > start && isSpaceRune(runes[end-1]) {
		end--
	}
	return runes[start:end]
}

func isSpaceRune(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r'
}

func normalizeOrder(items []Todo) {
	for i := range items {
		items[i].Order = i
	}
}

func dueLocked(items []Todo, now time.Time) []Todo {
	nowValue := float64(now.UnixNano()) / 1e9
	out := make([]Todo, 0)
	for _, item := range items {
		if item.Completed || item.DueAt == nil {
			continue
		}
		if *item.DueAt <= nowValue {
			out = append(out, item)
		}
	}
	return out
}

func reminderKey(item Todo) string {
	if item.DueAt == nil {
		return item.ID
	}
	return fmt.Sprintf("%s:%f", item.ID, *item.DueAt)
}

func randomID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成待办 ID 失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
