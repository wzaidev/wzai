package monitor

import "testing"

// 测试监控事件存储。对应 Python 的 event_store。

func TestEventStore_RecordAndReplay(t *testing.T) {
	now := 0.0
	s := NewEventStore(func() float64 { return now })
	e1 := s.Record("message.ingested", map[string]any{"session_id": "s1"})
	if e1.EventID != 1 {
		t.Fatalf("首条 event_id 应为 1，实际 %d", e1.EventID)
	}
	now = 1.0
	e2 := s.Record("message.sent", map[string]any{"session_id": "s1"})
	if e2.EventID != 2 {
		t.Fatalf("第二条 event_id 应为 2，实际 %d", e2.EventID)
	}

	replay := s.Replay(0, 10)
	if len(replay) != 2 {
		t.Fatalf("应回放 2 条，实际 %d", len(replay))
	}
	replay2 := s.Replay(1, 10)
	if len(replay2) != 1 {
		t.Fatalf("since=1 应回放 1 条，实际 %d", len(replay2))
	}
}

func TestEventStore_SessionPage(t *testing.T) {
	now := 0.0
	s := NewEventStore(func() float64 { return now })
	s.Record("message.ingested", map[string]any{"session_id": "s1"})
	s.Record("stage.status", map[string]any{"session_id": "s1"}) // 不计入会话消息历史
	now = 1.0
	s.Record("message.sent", map[string]any{"session_id": "s1"})
	s.Record("message.ingested", map[string]any{"session_id": "s2"})

	page := s.LoadSessionPage("s1", 0, 10)
	if page.Total != 2 {
		t.Fatalf("s1 应有 2 条消息事件，实际 %d", page.Total)
	}
	if len(page.Events) != 2 {
		t.Fatalf("应返回 2 条事件，实际 %d", len(page.Events))
	}
}

func TestEventStore_SubagentEvents(t *testing.T) {
	s := NewEventStore(nil)
	s.Record("subagent.started", map[string]any{"session_id": "s1"})
	s.Record("message.ingested", map[string]any{"session_id": "s1"})
	s.Record("subagent.finished", map[string]any{"session_id": "s1"})

	events := s.LoadSubagentEvents("s1")
	if len(events) != 2 {
		t.Fatalf("应有 2 条子代理事件，实际 %d", len(events))
	}
}

func TestEventStore_SessionSummaries(t *testing.T) {
	s := NewEventStore(nil)
	s.Record("message.ingested", map[string]any{"session_id": "s1"})
	s.Record("message.ingested", map[string]any{"session_id": "s2"})
	s.Record("message.sent", map[string]any{"session_id": "s1"})

	summaries := s.LoadSessionSummaries()
	if len(summaries) != 2 {
		t.Fatalf("应有 2 个会话摘要，实际 %d", len(summaries))
	}
}

func TestEventStore_CleanupByAge(t *testing.T) {
	now := 0.0
	s := NewEventStore(func() float64 { return now })
	s.Record("message.ingested", map[string]any{"session_id": "s1"})
	if s.Count() != 1 {
		t.Fatalf("应有 1 条事件，实际 %d", s.Count())
	}
	// 推进时间到过期之后
	now = float64(MaxEventAgeHours+1) * 3600
	s.Record("message.ingested", map[string]any{"session_id": "s1"})
	// 第一条应已被清理（Record 内部或手动 Cleanup）
	s.Cleanup()
	if s.Count() > 1 {
		t.Fatalf("过期事件应被清理，剩余 %d", s.Count())
	}
}
