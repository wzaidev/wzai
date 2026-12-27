package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp_agent.py 的 session/update 主处理与批调度回归测试：
//   - 文本/思考/图片 chunk、tool_call(_update)、plan/plan_update/plan_removed、usage/mode/config、replay 屏蔽；
//   - _can_schedule_scope / _scope_needs_drain_barrier / select_next_runnable_batch(excluded)；
//   - _drain_uncertain_pending 清理并落盘告警。

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

func lastHistoryRecord(a *AcpAgent) *HistoryRecord {
	records := a.history.Records()
	if len(records) == 0 {
		return nil
	}
	rec := records[len(records)-1]
	return &rec
}

func TestAcpAgentHandleUpdateMessagesToolsPlans(t *testing.T) {
	a, _ := newTestAcpAgent(t, nil)
	a.BindOpenSession("chat-1", "sid-1")
	session := a.SessionByScope("chat-1")
	require.NotNil(t, session)
	event := NewActivityEvent()
	session.Lock()
	session.ActivityEvent = event
	session.Unlock()

	// ---- ① 文本流式片段 ----
	signal := event.Wait()
	err := a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "m-1",
			"content":       map[string]any{"type": "text", "text": "你好"},
		},
	})
	require.NoError(t, err)
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal("文本 chunk 应触发活动信号")
	}
	rec := lastHistoryRecord(a)
	require.NotNil(t, rec)
	require.Len(t, rec.Items, 1)
	require.Len(t, rec.Items[0].Parts, 1)
	assert.Equal(t, "text", rec.Items[0].Parts[0].Type)
	assert.Equal(t, "你好", rec.Items[0].Parts[0].Text)
	assert.Equal(t, "assistant", rec.Items[0].Meta["item_type"])
	assert.Equal(t, "m-1", rec.Items[0].Meta["logical_turn_id"])
	assert.Equal(t, "chat-1", rec.ChatID)
	assert.Equal(t, "chat-1", rec.ScopeKey)
	assert.Equal(t, "step", rec.Kind)

	// ---- ② 思考片段更新 LastThought ----
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "agent_thought_chunk",
			"content":       map[string]any{"type": "text", "text": "思考内容"},
		},
	})
	require.NoError(t, err)
	rec = lastHistoryRecord(a)
	require.NotNil(t, rec)
	assert.Equal(t, "reasoning", rec.Items[0].Meta["item_type"])
	assert.Contains(t, string(sessionSnapshotJSON(a, "chat-1")), "思考内容")

	// ---- ③ 图片 chunk 落盘 ----
	pngData := []byte("\x89PNG\r\n\x1a\npayload")
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content": map[string]any{
				"type":     "image",
				"mimeType": "image/png",
				"data":     base64.StdEncoding.EncodeToString(pngData),
			},
		},
	})
	require.NoError(t, err)
	rec = lastHistoryRecord(a)
	require.NotNil(t, rec)
	require.Len(t, rec.Items[0].Parts, 1)
	assert.Equal(t, "image", rec.Items[0].Parts[0].Type)
	assert.NotEmpty(t, rec.Items[0].Parts[0].ImageFile)
	_, err = os.Stat(filepath.Join(a.history.Root(), "images", rec.Items[0].Parts[0].ImageFile))
	assert.NoError(t, err)

	// ---- ④ tool_call / tool_call_update ----
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "call-1",
			"title":         "edit_file",
			"status":        "in_progress",
			"rawInput":      map[string]any{"path": "a.txt"},
		},
	})
	require.NoError(t, err)
	rec = lastHistoryRecord(a)
	require.NotNil(t, rec)
	assert.Equal(t, "tool", rec.Items[0].Meta["action_type"])
	assert.Equal(t, "call-1", rec.Items[0].Meta["call_id"])
	// 在途工具调用应被权限控制器缓存。
	session.Lock()
	tracked := session.TrackedToolCalls["call-1"]
	session.Unlock()
	require.NotNil(t, tracked)
	assert.Equal(t, "edit_file", tracked["title"])
	assert.Contains(t, string(sessionSnapshotJSON(a, "chat-1")), "edit_file")

	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "call-1",
			"status":        "completed",
			"rawOutput":     map[string]any{"ok": true},
		},
	})
	require.NoError(t, err)
	rec = lastHistoryRecord(a)
	require.NotNil(t, rec)
	assert.Equal(t, "call-1", rec.Items[0].Meta["call_id"])
	// tool_call_update 记录结果字段（通过原始历史 JSON 校验）。
	rolloutBytes, err := os.ReadFile(filepath.Join(a.history.Root(), "rollout.jsonl"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(rolloutBytes)), "\n")
	require.NotEmpty(t, lines)
	lastLine := lines[len(lines)-1]
	assert.Contains(t, lastLine, `"display_kind":"tool_result"`)
	assert.Contains(t, lastLine, `"success":true`)
	assert.Contains(t, lastLine, `"tool_name":"edit_file"`)

	// 超长 rawOutput 应被 BoundToolOutput 截断。
	huge := strings.Repeat("X", MaxPersistedToolOutputBytes+100)
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "call-1",
			"status":        "failed",
			"rawOutput":     huge,
		},
	})
	require.NoError(t, err)
	rolloutBytes, _ = os.ReadFile(filepath.Join(a.history.Root(), "rollout.jsonl"))
	lines = strings.Split(strings.TrimSpace(string(rolloutBytes)), "\n")
	lastLine = lines[len(lines)-1]
	assert.Contains(t, lastLine, `"success":false`)
	assert.Contains(t, lastLine, "[truncated")
	assert.Less(t, len(lastLine), MaxPersistedToolOutputBytes*2)

	// ---- ⑤ plan / plan_update / plan_removed ----
	historyBefore := a.history.Len()
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "plan",
			"planId":        "p1",
			"entries": []any{
				map[string]any{"content": "第一步", "status": "completed"},
				map[string]any{"content": "第二步", "status": "in_progress"},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, historyBefore+1, a.history.Len())
	rec = lastHistoryRecord(a)
	require.NotNil(t, rec)
	assert.Equal(t, "plan", rec.Items[0].Meta["action_type"])
	assert.Equal(t, "1/2", rec.Items[0].Meta["display_summary"])
	assert.Equal(t, "in_progress", rec.Items[0].Meta["status"])
	rolloutBytes, _ = os.ReadFile(filepath.Join(a.history.Root(), "rollout.jsonl"))
	lastLine = strings.Split(strings.TrimSpace(string(rolloutBytes)), "\n")[len(strings.Split(strings.TrimSpace(string(rolloutBytes)), "\n"))-1]
	assert.Contains(t, lastLine, `"display_kind":"plan"`)
	assert.Contains(t, lastLine, `"plan_entries":[`)

	// 相同计划重复通知不产生新记录。
	historyBefore = a.history.Len()
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "plan",
			"planId":        "p1",
			"entries": []any{
				map[string]any{"content": "第一步", "status": "completed"},
				map[string]any{"content": "第二步", "status": "in_progress"},
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, historyBefore, a.history.Len())

	// 嵌套 plan.planId 与 markdown 形式。
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "plan_update",
			"plan": map[string]any{
				"type":    "markdown",
				"planId":  "p2",
				"content": "- [x] 完成项\n- [ ] 待办项",
			},
		},
	})
	require.NoError(t, err)
	rec = lastHistoryRecord(a)
	require.NotNil(t, rec)
	assert.Equal(t, "2/4", rec.Items[0].Meta["display_summary"], "p1 与 p2 两个计划条目合并统计")

	// plan_removed 清除并记录空计划。
	historyBefore = a.history.Len()
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "plan_removed",
			"planId":        "p2",
		},
	})
	require.NoError(t, err)
	require.Equal(t, historyBefore+1, a.history.Len())
	rec = lastHistoryRecord(a)
	require.NotNil(t, rec)
	assert.Equal(t, "0/0", rec.Items[0].Meta["display_summary"])
	// 再次移除不存在的计划不产生记录。
	historyBefore = a.history.Len()
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update":    map[string]any{"sessionUpdate": "plan_removed", "planId": "p2"},
	})
	require.NoError(t, err)
	assert.Equal(t, historyBefore, a.history.Len())

	// ---- ⑥ usage / current_mode / config_options / 普通 activity ----
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "usage_update",
			"usage":         map[string]any{"inputTokens": 10, "outputTokens": 5},
		},
	})
	require.NoError(t, err)

	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update":    map[string]any{"sessionUpdate": "current_mode_update", "currentModeId": "plan"},
	})
	require.NoError(t, err)
	assert.Equal(t, "plan", a.tracker.GetSessionModes("chat-1")["current_mode_id"])

	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "config_option_update",
			"configOptions": []any{
				map[string]any{"id": "thinking", "type": "boolean", "name": "Thinking", "currentValue": true},
			},
		},
	})
	require.NoError(t, err)
	opts := a.tracker.GetSessionConfigOptions("chat-1")
	require.Len(t, opts, 1)
	assert.Equal(t, "thinking", opts[0]["id"])

	// 普通 activity 更新（terminal_output_chunk）只刷新活动信号，不写历史。
	historyBefore = a.history.Len()
	signal = event.Wait()
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update":    map[string]any{"sessionUpdate": "terminal_output_chunk"},
	})
	require.NoError(t, err)
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal("terminal_output_chunk 应触发活动信号")
	}
	assert.Equal(t, historyBefore, a.history.Len())

	// 未知事件不报错、不写历史。
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update":    map[string]any{"sessionUpdate": "something_unknown"},
	})
	require.NoError(t, err)
	assert.Equal(t, historyBefore, a.history.Len())
}

func sessionSnapshotJSON(a *AcpAgent, scopeKey string) string {
	snap := a.tracker.Snapshot(SnapshotOptions{})
	data, _ := json.Marshal(snap)
	return string(data)
}

func TestAcpAgentHandleUpdateReplayAndAbandoned(t *testing.T) {
	a, _ := newTestAcpAgent(t, nil)
	a.BindOpenSession("chat-1", "sid-1")
	session := a.SessionByScope("chat-1")
	require.NotNil(t, session)

	// 绑定会话进入 replay 状态后，只静默恢复 plan 与 usage，屏蔽消息/控制帧。
	session.Lock()
	session.ReplayingSessionID = "sid-replay"
	session.Unlock()
	a.tracker.SetSessionModes("chat-1", map[string]any{
		"currentModeId":  "act",
		"availableModes": []any{map[string]any{"id": "act", "name": "Act"}},
	})
	historyBefore := a.history.Len()

	err := a.HandleUpdate(map[string]any{
		"sessionId": "sid-replay",
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "历史消息"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, historyBefore, a.history.Len(), "replay 消息帧应被屏蔽")

	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-replay",
		"update":    map[string]any{"sessionUpdate": "current_mode_update", "currentModeId": "plan"},
	})
	require.NoError(t, err)
	assert.Equal(t, "act", a.tracker.GetSessionModes("chat-1")["current_mode_id"], "replay 模式帧应被屏蔽")

	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-replay",
		"update": map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "replay-call",
			"status":        "in_progress",
		},
	})
	require.NoError(t, err)
	session.Lock()
	_, trackedReplay := session.TrackedToolCalls["replay-call"]
	session.Unlock()
	assert.False(t, trackedReplay, "replay 工具帧应被屏蔽")

	// replay 下的 plan 仍静默恢复。
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-replay",
		"update": map[string]any{
			"sessionUpdate": "plan",
			"entries":       []any{map[string]any{"content": "恢复计划", "status": "pending"}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, historyBefore, a.history.Len(), "replay 恢复 plan 不写历史")

	// 清除 replay 状态后，meta.isReplay 仍能屏蔽历史消息；正常帧恢复写入。
	session.Lock()
	session.ReplayingSessionID = ""
	session.Unlock()
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"_meta":     map[string]any{"isReplay": true},
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "回放"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, historyBefore, a.history.Len())

	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "正常"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, historyBefore+1, a.history.Len())

	// 已摘除会话的更新直接忽略。
	a.mu.Lock()
	a.abandoned["sid-1"] = struct{}{}
	a.mu.Unlock()
	err = a.HandleUpdate(map[string]any{
		"sessionId": "sid-1",
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "不应写入"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, historyBefore+1, a.history.Len())

	// 畸形/未知会话参数不 panic 不写历史。
	for _, params := range []map[string]any{
		{},
		{"sessionId": 123},
		{"sessionId": "sid-1"},
		{"sessionId": "sid-1", "update": "bad"},
		{"sessionId": "sid-1", "update": map[string]any{"sessionUpdate": 1}},
		{"sessionId": "unknown", "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "x"}}},
	} {
		require.NoError(t, a.HandleUpdate(params))
	}
	assert.Equal(t, historyBefore+1, a.history.Len())
}

func TestAcpAgentSchedulingRulesAndDrainPending(t *testing.T) {
	// ---- ① CanScheduleScope 基础 ----
	a, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 2
	})
	assert.True(t, a.CanScheduleScope("chat-new", nil), "空载时新会话可调度")

	a.BindOpenSession("chat-a", "sid-a")
	a.BindOpenSession("chat-b", "sid-b")
	// 两个会话都空闲：即便达到 max_chat_sessions 仍允许新会话（可驱逐空闲）。
	assert.True(t, a.CanScheduleScope("chat-c", nil))

	// chat-a 活跃 + 无连接时不可调度新会话。
	sessionA := a.SessionByScope("chat-a")
	sessionA.Lock()
	sessionA.Active = true
	sessionA.Unlock()
	busy := map[string]struct{}{"chat-a": {}}
	assert.False(t, a.CanScheduleScope("chat-c", busy))

	// 健康连接但未声明 session/close 仍不可超限。
	conn, _ := newScriptedACPPair(t, func(req *RPCRequest) scriptedReply {
		return scriptedReply{result: map[string]any{}}
	})
	t.Cleanup(func() { _ = conn.Close() })
	a.SetConnection(conn)
	assert.False(t, a.CanScheduleScope("chat-c", busy))

	// 声明 session/close 且存在空闲会话可驱逐 ⇒ 可调度。
	a.SetCapabilities(map[string]any{
		"sessionCapabilities": map[string]any{"close": map[string]any{}},
	})
	assert.True(t, a.CanScheduleScope("chat-c", busy))
	// 全部会话活跃（无空闲可驱逐）⇒ 不可调度。
	sessionB := a.SessionByScope("chat-b")
	sessionB.Lock()
	sessionB.Active = true
	sessionB.Unlock()
	busyAB := map[string]struct{}{"chat-a": {}, "chat-b": {}}
	assert.False(t, a.CanScheduleScope("chat-c", busyAB))

	// 回收中不可调度。
	a.mu.Lock()
	a.recycleFlag = true
	a.mu.Unlock()
	assert.False(t, a.CanScheduleScope("chat-a", nil))
	a.mu.Lock()
	a.recycleFlag = false
	a.mu.Unlock()

	// 连接失败时仅允许无活跃/待建会话的情况。
	conn.Close()
	assert.False(t, a.CanScheduleScope("chat-new", busyAB))

	// 已保存但被废弃的 session_id 仅在无活跃/待建会话时可重新调度。
	a2, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 1
	})
	a2.mu.Lock()
	a2.backendState["sessions"] = map[string]any{
		"chat-old": map[string]any{"session_id": "sid-old"},
	}
	a2.abandoned["sid-old"] = struct{}{}
	a2.mu.Unlock()
	assert.True(t, a2.CanScheduleScope("chat-old", nil))
	assert.False(t, a2.CanScheduleScope("chat-old", map[string]struct{}{"chat-x": {}}))

	// pending_open_slots 占用容量。
	a3, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 1
	})
	a3.BindOpenSession("chat-open", "sid-open")
	a3.mu.Lock()
	a3.pendingSlots["open:1"] = struct{}{}
	a3.mu.Unlock()
	assert.True(t, a3.CanScheduleScope("chat-open", nil), "已打开会话直接复用不受限")
	assert.False(t, a3.CanScheduleScope("chat-new", map[string]struct{}{"chat-x": {}}))

	// shared 模式恒允许调度。
	shared, _ := newTestAcpAgent(t, func(c *config.AgentConfig) { c.SessionScope = "shared" })
	shared.mu.Lock()
	shared.recycleFlag = true
	shared.mu.Unlock()
	assert.True(t, shared.CanScheduleScope("anything", nil))

	// ---- ② ScopeNeedsDrainBarrier ----
	barrierAgent, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 1
	})
	barrierAgent.BindOpenSession("chat-a", "sid-a")
	barrierAgent.SetConnection(conn) // conn 已关闭，failure 非空
	sessionA2 := barrierAgent.SessionByScope("chat-a")
	sessionA2.Lock()
	sessionA2.Active = true
	sessionA2.Unlock()
	assert.False(t, barrierAgent.ScopeNeedsDrainBarrier("chat-a", nil), "忙碌会话自身不触发栅栏")
	healthyConn, _ := newScriptedACPPair(t, func(req *RPCRequest) scriptedReply {
		return scriptedReply{result: map[string]any{}}
	})
	t.Cleanup(func() { _ = healthyConn.Close() })
	barrierAgent.SetConnection(healthyConn)
	// 无空闲可驱逐（唯一会话活跃） ⇒ CanSchedule 为 false 且 allBusy 非空 ⇒ 触发栅栏。
	assert.False(t, barrierAgent.CanScheduleScope("chat-b", nil))
	assert.True(t, barrierAgent.ScopeNeedsDrainBarrier("chat-b", nil))

	// ---- ③ SelectNextRunnableBatchExcluding ----
	sched, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 1
	})
	idA, err := sched.Enqueue("A", nil, "user", "chat-A", "")
	require.NoError(t, err)
	idB, err := sched.Enqueue("B", nil, "user", "chat-B", "")
	require.NoError(t, err)
	scope, batch, ok := sched.SelectNextRunnableBatchExcluding(nil, nil)
	require.True(t, ok)
	assert.Equal(t, "chat-A", scope)
	require.Len(t, batch, 1)
	assert.Equal(t, idA, batch[0]["id"])
	scope, batch, ok = sched.SelectNextRunnableBatchExcluding(nil, map[string]struct{}{"chat-A": {}})
	require.True(t, ok)
	assert.Equal(t, "chat-B", scope)
	require.Len(t, batch, 1)
	assert.Equal(t, idB, batch[0]["id"])
	// chat-A 活跃且已打开，唯一名额已占满 ⇒ chat-B 不能调度。
	sched.BindOpenSession("chat-A", "sid-A")
	sessionSched := sched.SessionByScope("chat-A")
	sessionSched.Lock()
	sessionSched.Active = true
	sessionSched.Unlock()
	_, _, ok = sched.SelectNextRunnableBatchExcluding(nil, nil)
	assert.False(t, ok)

	// shared 模式忽略 per_chat 占用。
	sharedSched, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.SessionScope = "shared"
		c.MaxChatSessions = 1
	})
	_, err = sharedSched.Enqueue("shared", nil, "user", "chat-A", "")
	require.NoError(t, err)
	scope, batch, ok = sharedSched.SelectNextRunnableBatchExcluding(nil, map[string]struct{}{"other": {}})
	require.True(t, ok)
	assert.Equal(t, SharedScopeKey, scope)
	require.Len(t, batch, 1)

	// ---- ④ DrainUncertainPending ----
	drain, _ := newTestAcpAgent(t, nil)
	drainID1, err := drain.Enqueue("one", nil, "user", "chat-1", "")
	require.NoError(t, err)
	drainID2, err := drain.Enqueue("two", nil, "user", "chat-1", "")
	require.NoError(t, err)
	drainID3, err := drain.Enqueue("three", nil, "user", "chat-2", "")
	require.NoError(t, err)
	drain.setPendingTurn("chat-1", map[string]any{"input_ids": []any{drainID1, drainID2}, "chat_id": "chat-1"})
	drain.setPendingTurn(LegacyPendingKey, map[string]any{"input_ids": []any{drainID3}})
	drain.setPendingTurn("chat-other", map[string]any{"input_ids": []any{"keep-me"}})
	historyBefore := drain.history.Len()

	drained := drain.DrainUncertainPending("chat-1")
	assert.Len(t, drained, 3)
	assert.Contains(t, drained, drainID1)
	assert.Contains(t, drained, drainID2)
	assert.Contains(t, drained, drainID3)
	snapshot := drain.inboxSnapshot()
	require.Empty(t, snapshot, "被清出的不确定任务应从 inbox 移除")
	assert.Equal(t, "", drain.PendingTurnChatID("chat-1"))
	assert.NotNil(t, drain.Pending()["input_ids"], "其他作用域的 pending 保留")
	assert.Equal(t, drain.history.Len(), historyBefore+1)
	rec := lastHistoryRecord(drain)
	require.NotNil(t, rec)
	assert.Contains(t, rec.Items[0].Parts[0].Text, "执行结果未知")
	// 落盘 state.json 已反映清理。
	stateMap, _, err := readJSONMapIfExists(drain.StatePath())
	require.NoError(t, err)
	backends := stateMap["backends"].(map[string]any)
	current := backends["acp"].(map[string]any)
	pendingTurns := current["pending_turns"].(map[string]any)
	assert.NotContains(t, pendingTurns, "chat-1")
	assert.Contains(t, pendingTurns, "chat-other")
	assert.NotContains(t, pendingTurns, LegacyPendingKey)
	assert.Empty(t, toMapSlice(stateMap["inbox"]))

	// 再次清理无 pending 时不写历史。
	historyBefore = drain.history.Len()
	drained = drain.DrainUncertainPending("chat-missing")
	assert.Empty(t, drained)
	assert.Equal(t, historyBefore, drain.history.Len())
}
