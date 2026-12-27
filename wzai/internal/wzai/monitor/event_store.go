package monitor

// 本文件移植 src/maisaka/monitor/event_store.py 的内存版本。
//
// 事件按自增 ID 顺序保存；超过 MAX_MONITOR_EVENT_RECORDS 或超过 MAX_MONITOR_EVENT_AGE_HOURS
// 的记录会被清理。支持回放、会话分页、子代理事件查询、会话摘要。

import (
	"sort"
	"sync"
	"time"
)

// EventStore 是进程内监控事件存储，对应 event_store 的 DB 存储的内存实现。
type EventStore struct {
	mu                  sync.RWMutex
	nextID              int64
	events              []Event
	recordsSinceCleanup int
	lastCleanupAt       float64
	now                 func() float64
}

// NewEventStore 创建事件存储。
func NewEventStore(nowFn func() float64) *EventStore {
	if nowFn == nil {
		nowFn = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }
	}
	return &EventStore{now: nowFn}
}

// Record 记录一条事件，返回带 event_id 的事件。
//
// 对应 Python 的 record_monitor_event。
func (s *EventStore) Record(eventType string, payload map[string]any) Event {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextID++
	now := s.now()
	ev := Event{
		EventID:   s.nextID,
		Type:      eventType,
		Payload:   sanitizePayload(payload, s.now),
		SessionID: extractSessionID(payload),
		CreatedAt: now,
	}
	s.events = append(s.events, ev)
	s.recordsSinceCleanup++
	if s.shouldCleanupLocked(now) {
		s.cleanupLocked()
	}
	return ev
}

// Replay 回放 sinceEventID 之后的事件，对应 replay_monitor_events。
func (s *EventStore) Replay(sinceEventID int64, limit int) []Event {
	if limit <= 0 {
		limit = DefaultReplayLimit
	}
	if limit > MaxReplayLimit {
		limit = MaxReplayLimit
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Event, 0)
	for _, ev := range s.events {
		if ev.EventID <= sinceEventID {
			continue
		}
		out = append(out, ev)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// LoadSessionPage 加载某会话的事件分页，对应 load_session_event_page。
func (s *EventStore) LoadSessionPage(sessionID string, offset, limit int) Page {
	if limit <= 0 {
		limit = DefaultHistoryPageSize
	}
	if limit > MaxHistoryPageSize {
		limit = MaxHistoryPageSize
	}
	if offset < 0 {
		offset = 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	matched := make([]Event, 0)
	for _, ev := range s.events {
		if ev.SessionID != sessionID {
			continue
		}
		if _, ok := SessionMessageEventTypes[ev.Type]; !ok {
			continue
		}
		matched = append(matched, ev)
	}
	total := len(matched)
	if offset >= total {
		return Page{Events: []Event{}, Total: total, Offset: offset, Limit: limit}
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return Page{Events: matched[offset:end], Total: total, Offset: offset, Limit: limit}
}

// LoadSubagentEvents 加载某会话的子代理事件，对应 load_session_subagent_events。
func (s *EventStore) LoadSubagentEvents(sessionID string) []Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Event, 0)
	for _, ev := range s.events {
		if ev.SessionID != sessionID {
			continue
		}
		if _, ok := SubagentHistoryEventTypes[ev.Type]; !ok {
			continue
		}
		out = append(out, ev)
	}
	if len(out) > MaxSubagentHistoryEvents {
		out = out[len(out)-MaxSubagentHistoryEvents:]
	}
	return out
}

// LoadSessionSummaries 返回所有会话的最新事件摘要，对应 load_session_summaries。
func (s *EventStore) LoadSessionSummaries() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()

	type summary struct {
		lastEventID int64
		event       Event
	}
	bySession := make(map[string]summary)
	for _, ev := range s.events {
		if ev.SessionID == "" {
			continue
		}
		current, ok := bySession[ev.SessionID]
		if !ok || ev.EventID > current.lastEventID {
			bySession[ev.SessionID] = summary{lastEventID: ev.EventID, event: ev}
		}
	}

	out := make([]map[string]any, 0, len(bySession))
	for sessionID, sm := range bySession {
		out = append(out, map[string]any{
			"session_id":    sessionID,
			"last_event_id": sm.lastEventID,
			"last_type":     sm.event.Type,
			"last_at":       sm.event.CreatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i]["last_event_id"].(int64) > out[j]["last_event_id"].(int64)
	})
	return out
}

// Cleanup 手动清理过期/超量事件，返回清理数量，对应 cleanup_monitor_events。
func (s *EventStore) Cleanup() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cleanupLocked()
}

// Count 返回当前事件数量（测试用）。
func (s *EventStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.events)
}

func (s *EventStore) shouldCleanupLocked(now float64) bool {
	if s.recordsSinceCleanup < CleanupCheckIntervalRecords &&
		now-s.lastCleanupAt < CleanupCheckIntervalSeconds {
		return false
	}
	s.recordsSinceCleanup = 0
	s.lastCleanupAt = now
	return true
}

func (s *EventStore) cleanupLocked() int {
	now := s.now()
	expireBefore := now - float64(MaxEventAgeHours)*3600

	kept := make([]Event, 0, len(s.events))
	removed := 0
	for _, ev := range s.events {
		if ev.CreatedAt < expireBefore {
			removed++
			continue
		}
		kept = append(kept, ev)
	}
	if len(kept) > MaxEventRecords {
		excess := len(kept) - MaxEventRecords
		kept = kept[excess:]
		removed += excess
	}
	s.events = kept
	return removed
}

func extractSessionID(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	if v, ok := payload["session_id"].(string); ok {
		return v
	}
	return ""
}

// sanitizePayload 递归规范化载荷，去除不可序列化的值并解析媒体路径。
//
// 对应 sanitize_monitor_payload / _sanitize_payload_value。
func sanitizePayload(payload map[string]any, _ func() float64) map[string]any {
	if payload == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(payload))
	for k, v := range payload {
		out[k] = sanitizeValue(v)
	}
	return out
}

func sanitizeValue(value any) any {
	switch v := value.(type) {
	case nil, string, bool, int, int64, float64:
		return v
	case float32:
		return float64(v)
	case int32:
		return int64(v)
	case time.Time:
		return v.Format(time.RFC3339)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = sanitizeValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sanitizeValue(item)
		}
		return out
	default:
		return v
	}
}
