// Package market 的本地用户反馈存储。
//
// 对应 Python 版 src/plugin_market/engagement.py 的 RatingRequest 与
// feedback.py 的评论分页口径：评分 1..5、评论最多 500 字、支持匿名。
// Go 版把反馈保存到本地 JSON，并按插件分页读取。
package market

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

const feedbackFileVersion = 1

// Feedback 是一条用户反馈。
type Feedback struct {
	ID        string `json:"id"`
	PluginID  string `json:"plugin_id"`
	UserID    string `json:"user_id"`
	Username  string `json:"username,omitempty"`
	Rating    *int   `json:"rating,omitempty"`
	Comment   string `json:"comment,omitempty"`
	Anonymous bool   `json:"anonymous"`
	CreatedAt string `json:"created_at"`
}

// FeedbackInput 是写入反馈的入参。
// Rating 为 nil 表示只评论不评分；Rating 与 Comment 至少提供一个。
type FeedbackInput struct {
	PluginID  string
	UserID    string
	Username  string
	Rating    *int
	Comment   string
	Anonymous bool
}

// FeedbackPage 是一页反馈。
type FeedbackPage struct {
	PluginID   string     `json:"plugin_id"`
	Items      []Feedback `json:"items"`
	Total      int        `json:"total"`
	Offset     int        `json:"offset"`
	Limit      int        `json:"limit"`
	NextOffset *int       `json:"next_offset,omitempty"`
}

// feedbackFile 是磁盘上的反馈文件结构。
type feedbackFile struct {
	Version int        `json:"version"`
	Items   []Feedback `json:"items"`
}

// FeedbackStore 是本地反馈存储。
type FeedbackStore struct {
	mu    sync.Mutex
	path  string
	items []Feedback
	seq   int64
	now   func() time.Time
}

// NewFeedbackStore 打开（必要时创建）反馈文件。
func NewFeedbackStore(path string) (*FeedbackStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("反馈文件路径不能为空")
	}
	store := &FeedbackStore{path: path, now: time.Now}
	if err := store.load(); err != nil {
		return nil, err
	}
	return store, nil
}

// SetClock 替换时间源（测试用）。
func (s *FeedbackStore) SetClock(fn func() time.Time) {
	if fn == nil {
		fn = time.Now
	}
	s.mu.Lock()
	s.now = fn
	s.mu.Unlock()
}

// Add 校验并写入一条反馈。
// 对应 Python 版 RatingRequest.validate_rating_or_comment。
func (s *FeedbackStore) Add(input FeedbackInput) (*Feedback, error) {
	pluginID := strings.TrimSpace(input.PluginID)
	userID := strings.TrimSpace(input.UserID)
	username := strings.TrimSpace(input.Username)
	comment := strings.TrimSpace(input.Comment)

	if pluginID == "" {
		return nil, ErrBadRequest("plugin_id 不能为空")
	}
	if len([]rune(pluginID)) > 200 {
		return nil, ErrBadRequest("plugin_id 长度不能超过 200")
	}
	if userID == "" {
		return nil, ErrBadRequest("user_id 不能为空")
	}
	if len([]rune(userID)) > 300 {
		return nil, ErrBadRequest("user_id 长度不能超过 300")
	}
	if input.Rating == nil && comment == "" {
		return nil, ErrBadRequest("rating 和 comment 至少需要提供一个")
	}
	if input.Rating != nil && (*input.Rating < 1 || *input.Rating > 5) {
		return nil, ErrBadRequest("rating 必须在 1 到 5 之间")
	}
	if len([]rune(comment)) > 500 {
		return nil, ErrBadRequest("comment 长度不能超过 500")
	}
	if len([]rune(username)) > 100 {
		return nil, ErrBadRequest("username 长度不能超过 100")
	}
	if !input.Anonymous && input.Username != "" && username == "" {
		return nil, ErrBadRequest("非匿名评价的用户名不能为空")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	now := s.now().UTC()
	item := Feedback{
		ID:        fmt.Sprintf("%d-%d", now.UnixNano(), s.seq),
		PluginID:  pluginID,
		UserID:    userID,
		Username:  username,
		Rating:    input.Rating,
		Comment:   comment,
		Anonymous: input.Anonymous,
		CreatedAt: now.Format(time.RFC3339),
	}
	if item.Anonymous {
		// 匿名评价不保存用户名，避免隐私字段落盘。
		item.Username = ""
	}
	s.items = append(s.items, item)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	result := item
	return &result, nil
}

// List 按插件分页读取反馈（最新在前）。
func (s *FeedbackStore) List(pluginID string, offset, limit int) (*FeedbackPage, error) {
	id := strings.TrimSpace(pluginID)
	if id == "" {
		return nil, ErrBadRequest("plugin_id 不能为空")
	}
	if offset < 0 {
		return nil, ErrBadRequest("offset 不能小于 0")
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		return nil, ErrBadRequest("limit 不能超过 100")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	matched := make([]Feedback, 0, len(s.items))
	for i := len(s.items) - 1; i >= 0; i-- {
		if strings.EqualFold(s.items[i].PluginID, id) {
			matched = append(matched, s.items[i])
		}
	}
	total := len(matched)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	items := append([]Feedback(nil), matched[offset:end]...)
	if items == nil {
		items = []Feedback{}
	}
	page := &FeedbackPage{
		PluginID: id,
		Items:    items,
		Total:    total,
		Offset:   offset,
		Limit:    limit,
	}
	if end < total {
		next := end
		page.NextOffset = &next
	}
	return page, nil
}

// Count 返回单个插件的反馈数量。
func (s *FeedbackStore) Count(pluginID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, item := range s.items {
		if strings.EqualFold(item.PluginID, strings.TrimSpace(pluginID)) {
			count++
		}
	}
	return count
}

// Total 返回所有反馈数量。
func (s *FeedbackStore) Total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

// load 从磁盘恢复反馈；文件不存在时保持空状态。
func (s *FeedbackStore) load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取插件反馈失败: %w", err)
	}
	var payload feedbackFile
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("插件反馈格式错误: %s: %w", s.path, err)
	}
	if payload.Version != feedbackFileVersion {
		return fmt.Errorf("插件反馈版本不支持: %d", payload.Version)
	}
	for _, item := range payload.Items {
		if strings.TrimSpace(item.PluginID) == "" || strings.TrimSpace(item.ID) == "" {
			return fmt.Errorf("插件反馈包含非法条目: %s", s.path)
		}
		if item.Rating != nil && (*item.Rating < 1 || *item.Rating > 5) {
			return fmt.Errorf("插件反馈评分非法: %s", item.ID)
		}
	}
	s.items = payload.Items
	return nil
}

// saveLocked 原子写盘；调用方必须持有锁。
func (s *FeedbackStore) saveLocked() error {
	payload := feedbackFile{Version: feedbackFileVersion, Items: s.items}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化插件反馈失败: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomic(s.path, data, 0o644); err != nil {
		return fmt.Errorf("写入插件反馈失败: %w", err)
	}
	return nil
}
