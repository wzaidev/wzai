package maisaka

// 本文件移植 src/maisaka/tool_result_store.py。
//
// 被整理过的工具原始结果的暂存：超长工具结果写入 Planner 历史时只保留子代理
// 整理后的结论，原文暂存在这里，Planner 需要整理里没有的细节时可以用
// read_tool_result 工具按编号取回。原文只保存在内存里。

import (
	"sync"
	"time"
)

// MaxStoredResultsPerSession 每个聊天最多暂存的原始结果条数。
const MaxStoredResultsPerSession = 20

// StoredToolResult 是一条暂存的工具原始结果，对应 Python 的 StoredToolResult。
type StoredToolResult struct {
	ResultID  string
	ToolName  string
	Content   string
	CreatedAt time.Time
}

// ToolResultStore 按聊天分组暂存工具原始结果，对应 Python 的 ToolResultStore。
//
// 进程级单例；线程安全。
type ToolResultStore struct {
	mu        sync.Mutex
	bySession map[string]map[string]StoredToolResult // sessionID -> resultID -> result
	order     map[string][]string                    // sessionID -> 按插入顺序的 resultID
	nextIndex map[string]int
}

// NewToolResultStore 创建暂存。
func NewToolResultStore() *ToolResultStore {
	return &ToolResultStore{
		bySession: make(map[string]map[string]StoredToolResult),
		order:     make(map[string][]string),
		nextIndex: make(map[string]int),
	}
}

// Save 暂存一条原始结果，返回在该聊天内唯一的短编号（如 r3）。
func (s *ToolResultStore) Save(sessionID, toolName, content string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextIndex[sessionID]++
	idx := s.nextIndex[sessionID]
	resultID := "r" + itoa(idx)

	if _, ok := s.bySession[sessionID]; !ok {
		s.bySession[sessionID] = make(map[string]StoredToolResult)
		s.order[sessionID] = []string{}
	}
	s.bySession[sessionID][resultID] = StoredToolResult{
		ResultID:  resultID,
		ToolName:  toolName,
		Content:   content,
		CreatedAt: time.Now(),
	}
	s.order[sessionID] = append(s.order[sessionID], resultID)

	// 超出上限时丢弃最早的。
	for len(s.order[sessionID]) > MaxStoredResultsPerSession {
		old := s.order[sessionID][0]
		s.order[sessionID] = s.order[sessionID][1:]
		delete(s.bySession[sessionID], old)
	}
	return resultID
}

// Get 按编号取回原始结果；已被淘汰或不存在时返回 false。
func (s *ToolResultStore) Get(sessionID, resultID string) (StoredToolResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.bySession[sessionID]
	if !ok {
		return StoredToolResult{}, false
	}
	result, ok := session[resultID]
	return result, ok
}

// itoa 简单的整数转字符串，避免 import strconv 在测试文件外。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	negative := n < 0
	if negative {
		n = -n
	}
	digits := [20]byte{}
	pos := len(digits)
	for n > 0 {
		pos--
		digits[pos] = byte('0' + n%10)
		n /= 10
	}
	if negative {
		pos--
		digits[pos] = '-'
	}
	return string(digits[pos:])
}
