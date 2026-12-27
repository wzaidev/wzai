// 本文件对应 Python 版 src/agent/history.py：
// 外接 Agent 的完整执行记录（rollout.jsonl），图片按内容哈希单独保存。
//
// Go 版在加载与追加时按 MaxHistoryMessages 裁剪，避免长期运行后记录无限增长。

package agent

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// HistoryPart 是执行记录中的一个内容块。
type HistoryPart struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	MIMEType  string `json:"mime_type,omitempty"`
	ImageFile string `json:"image_file,omitempty"`
}

// HistoryItem 是一条执行记录中的上下文项。
//
// DisplayKind / PlanEntries / ToolCall / ToolName / Success / Output 用于 ACP
// session/update 派生的步骤记录（plan 与 tool_result 展示字段）。
type HistoryItem struct {
	ItemType    string           `json:"item_type,omitempty"`
	Meta        map[string]any   `json:"meta,omitempty"`
	Parts       []HistoryPart    `json:"parts"`
	DisplayKind string           `json:"display_kind,omitempty"`
	PlanEntries []map[string]any `json:"plan_entries,omitempty"`
	ToolCall    map[string]any   `json:"tool_call,omitempty"`
	ToolName    string           `json:"tool_name,omitempty"`
	Success     *bool            `json:"success,omitempty"`
	Output      string           `json:"output,omitempty"`
}

// HistoryRecord 是一轮输入或输出。
type HistoryRecord struct {
	ID       string        `json:"id"`
	Time     string        `json:"time"`
	Kind     string        `json:"kind"`
	Items    []HistoryItem `json:"items"`
	ReplyTo  string        `json:"reply_to,omitempty"`
	ChatID   string        `json:"chat_id,omitempty"`
	ScopeKey string        `json:"scope_key,omitempty"`
}

// pendingHistoryStream 是流式片段的待刷写缓冲（对应 Python _pending）。
type pendingHistoryStream struct {
	Key    string
	Record HistoryRecord
}

// History 是线程安全的执行记录存储。
type History struct {
	root        string
	maxMessages int
	// maxInMemory 是内存记录上限（Python MAX_IN_MEMORY_RECORDS=1000）；
	// maxMessages<=0 的 v1.5 模式下生效且不裁剪文件。
	maxInMemory int
	mu          sync.Mutex
	records     []HistoryRecord
	recordIDs   map[string]struct{}
	// baseIndex / generation 供增量事件快照与客户端代次校验使用。
	baseIndex   int
	generation  string
	pending     *pendingHistoryStream
	streamTimer *time.Timer
}

// NewHistory 创建执行记录；root 通常为 data/agent。
//
// maxMessages>0 保持旧版按条数裁剪文件语义；maxMessages<=0 时使用 v1.5
// 无文件裁剪 + 内存上限逻辑（见 NewAgentHistory）。
func NewHistory(root string, maxMessages int) *History {
	if maxMessages <= 0 {
		maxMessages = 40
	}
	return &History{
		root:        root,
		maxMessages: maxMessages,
		maxInMemory: MaxHistoryInMemoryRecords,
		recordIDs:   make(map[string]struct{}),
		generation:  newUUID(),
	}
}

// MaxHistoryInMemoryRecords 与 Python AgentHistory.MAX_IN_MEMORY_RECORDS 一致。
const MaxHistoryInMemoryRecords = 1000

// StreamFlushDelay 与 Python AgentHistory.STREAM_FLUSH_DELAY 一致。
const StreamFlushDelay = 500 * time.Millisecond

// NewAgentHistory 创建 v1.5 语义的执行记录（不裁剪 rollout 文件，内存保留最近 1000 条）。
func NewAgentHistory(root string) *History {
	return &History{
		root:        root,
		maxMessages: 0,
		maxInMemory: MaxHistoryInMemoryRecords,
		recordIDs:   make(map[string]struct{}),
		generation:  newUUID(),
	}
}

// Root 返回记录根目录。
func (h *History) Root() string { return h.root }

// MaxMessages 返回保留上限。
func (h *History) MaxMessages() int { return h.maxMessages }

// SetMaxMessages 调整保留上限并立即裁剪。
func (h *History) SetMaxMessages(n int) error {
	if n <= 0 {
		return errors.New("历史保留条数必须大于 0")
	}
	h.mu.Lock()
	h.maxMessages = n
	h.mu.Unlock()
	return h.Trim()
}

// rolloutPath 返回 rollout.jsonl 路径。
func (h *History) rolloutPath() string { return filepath.Join(h.root, "rollout.jsonl") }

// Load 读取 rollout.jsonl，并按上限裁剪（v1.5 模式只加载尾部 1000 条，不改文件）。
func (h *History) Load() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.streamTimer != nil {
		h.streamTimer.Stop()
		h.streamTimer = nil
	}
	h.pending = nil
	if err := os.MkdirAll(h.root, 0o755); err != nil {
		return fmt.Errorf("创建 Agent 数据目录失败: %w", err)
	}
	h.generation = newUUID()
	h.baseIndex = 0
	if h.maxMessages <= 0 {
		return h.loadTailLocked()
	}
	file, err := os.Open(h.rolloutPath())
	if err != nil {
		if os.IsNotExist(err) {
			h.records = nil
			h.recordIDs = make(map[string]struct{})
			return nil
		}
		return fmt.Errorf("读取 Agent 执行记录失败: %w", err)
	}
	defer file.Close()

	records := make([]HistoryRecord, 0)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var record HistoryRecord
		if err := json.Unmarshal(line, &record); err != nil {
			return fmt.Errorf("解析 Agent 执行记录失败: %w", err)
		}
		if record.ID == "" {
			continue
		}
		records = append(records, record)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("读取 Agent 执行记录失败: %w", err)
	}
	h.records = records
	h.rebuildIDsLocked()
	return h.trimLocked()
}

// Append 追加一条记录并落盘；重复 ID 会被忽略。
//
// 对应 Python 版 append：pending 写入与 rollout 提交之间即使进程中断，
// 也不会重复提交同一回合。
func (h *History) Append(record HistoryRecord) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.appendRecordLocked(record)
}

// Records 返回记录副本。
func (h *History) Records() []HistoryRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]HistoryRecord, len(h.records))
	copy(out, h.records)
	return out
}

// Len 返回当前记录条数。
func (h *History) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.records)
}

// Trim 按 MaxHistoryMessages 裁剪并原子重写 rollout.jsonl。
// 返回被删除的记录数。
func (h *History) Trim() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.trimLocked()
}

// trimLocked 在持锁状态下裁剪。
func (h *History) trimLocked() error {
	if h.maxMessages <= 0 || len(h.records) <= h.maxMessages {
		return nil
	}
	h.records = append([]HistoryRecord(nil), h.records[len(h.records)-h.maxMessages:]...)
	h.rebuildIDsLocked()

	// 原子重写：先写临时文件再 rename，避免裁剪过程中崩溃留下半截文件。
	temp := h.rolloutPath() + ".tmp"
	file, err := os.OpenFile(temp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("写入裁剪后的 Agent 执行记录失败: %w", err)
	}
	for _, record := range h.records {
		data, err := json.Marshal(record)
		if err != nil {
			_ = file.Close()
			return fmt.Errorf("序列化 Agent 执行记录失败: %w", err)
		}
		if _, err := file.Write(append(data, '\n')); err != nil {
			_ = file.Close()
			return fmt.Errorf("写入裁剪后的 Agent 执行记录失败: %w", err)
		}
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("关闭裁剪后的 Agent 执行记录失败: %w", err)
	}
	if err := os.Rename(temp, h.rolloutPath()); err != nil {
		return fmt.Errorf("替换 Agent 执行记录失败: %w", err)
	}
	return nil
}

func (h *History) rebuildIDsLocked() {
	h.recordIDs = make(map[string]struct{}, len(h.records))
	for _, record := range h.records {
		h.recordIDs[record.ID] = struct{}{}
	}
}

// PackImages 把图片内容块写入 root/images，返回带 image_file 的副本。
//
// 对应 Python 版 pack：图片不进入 JSON 文本，而是按哈希单独保存。
func (h *History) PackImages(items []HistoryItem) ([]HistoryItem, error) {
	out := make([]HistoryItem, 0, len(items))
	for _, item := range items {
		copied := HistoryItem{Meta: item.Meta, Parts: make([]HistoryPart, 0, len(item.Parts))}
		for _, part := range item.Parts {
			if part.Type != "image" || part.Text == "" {
				copied.Parts = append(copied.Parts, part)
				continue
			}
			data, err := base64.StdEncoding.DecodeString(part.Text)
			if err != nil {
				return nil, fmt.Errorf("解析执行记录图片失败: %w", err)
			}
			attachment, err := SaveImageAttachment(filepath.Join(h.root, "images"), data)
			if err != nil {
				return nil, err
			}
			copied.Parts = append(copied.Parts, HistoryPart{
				Type:      "image",
				MIMEType:  attachment.MIMEType,
				ImageFile: filepath.Base(attachment.Path),
			})
		}
		out = append(out, copied)
	}
	return out, nil
}

// UnpackImages 读取 image_file 并回填 base64，对应 Python 版 unpack。
func (h *History) UnpackImages(items []HistoryItem) ([]HistoryItem, error) {
	out := make([]HistoryItem, 0, len(items))
	for _, item := range items {
		copied := HistoryItem{Meta: item.Meta, Parts: make([]HistoryPart, 0, len(item.Parts))}
		for _, part := range item.Parts {
			if part.Type != "image" || part.ImageFile == "" {
				copied.Parts = append(copied.Parts, part)
				continue
			}
			// image_file 来自磁盘上的执行记录，属于不可信输入：
			// 必须校验为纯文件名，防止 ../ 之类的路径穿越读取任意文件。
			if err := validateImageFileName(part.ImageFile); err != nil {
				return nil, err
			}
			data, err := os.ReadFile(filepath.Join(h.root, "images", part.ImageFile))
			if err != nil {
				return nil, fmt.Errorf("读取执行记录图片失败: %w", err)
			}
			copied.Parts = append(copied.Parts, HistoryPart{
				Type:     "image",
				MIMEType: part.MIMEType,
				Text:     base64.StdEncoding.EncodeToString(data),
			})
		}
		out = append(out, copied)
	}
	return out, nil
}

// validateImageFileName 校验执行记录中的图片文件名必须是纯文件名。
func validateImageFileName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("执行记录图片文件名为空")
	}
	if name != filepath.Base(name) || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return fmt.Errorf("非法的执行记录图片文件名: %q", name)
	}
	return nil
}
