// Package monitor 移植 src/maisaka/monitor，提供 Maisaka 实时监控事件存储。
//
// 对应 Python 文件：
//   - event_store.py：事件记录、回放、会话分页、清理
//   - events.py：事件广播（部分）
//   - display_utils / message_payload / planner_delta / tool_media：载荷规范化
//
// Go 版本用内存环形存储实现事件记录与回放，保持与 Python 版一致的常量、
// 事件类型与分页语义；持久化由上层决定。
package monitor

// 常量对应 event_store.py。
const (
	SchemaVersion               = 1
	MaxEventRecords             = 10000
	MaxEventAgeHours            = 72
	DefaultReplayLimit          = 1000
	MaxReplayLimit              = MaxEventRecords
	DefaultHistoryPageSize      = 100
	MaxHistoryPageSize          = 500
	MaxSubagentHistoryEvents    = 500
	CleanupCheckIntervalRecords = 200
	CleanupCheckIntervalSeconds = 60
)

// SessionMessageEventTypes 是计入会话消息历史的事件类型。
var SessionMessageEventTypes = map[string]struct{}{
	"message.ingested": {},
	"message.sent":     {},
}

// SubagentHistoryEventTypes 是子代理历史事件类型。
var SubagentHistoryEventTypes = map[string]struct{}{
	"subagent.started":     {},
	"subagent.round":       {},
	"subagent.tool_result": {},
	"subagent.finished":    {},
}

// Event 是一条监控事件，对应 event_store 里从 DB 记录映射的回放事件。
type Event struct {
	EventID   int64          `json:"event_id"`
	Type      string         `json:"type"`
	Payload   map[string]any `json:"payload"`
	SessionID string         `json:"session_id,omitempty"`
	CreatedAt float64        `json:"created_at"`
}

// Page 是会话事件分页结果，对应 MonitorEventPage。
type Page struct {
	Events []Event `json:"events"`
	Total  int     `json:"total"`
	Offset int     `json:"offset"`
	Limit  int     `json:"limit"`
}
