package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp_agent.py 状态核心的回归测试：
//   - 会话注册表 LRU / scope 解析 / 回合令牌 / 取消回执 / PermissionHost；
//   - state.json 持久化、enqueue/record、撤回、队列取消与恢复；
//   - ApplyControlPayload / set_session_mode / set_session_config / DetachAbandonedSession。

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
)

func newTestAcpAgent(t *testing.T, mutate func(*config.AgentConfig)) (*AcpAgent, *Service) {
	t.Helper()
	cfg := config.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.ACPCwd = t.TempDir()
	if mutate != nil {
		mutate(&cfg)
	}
	svc := New(cfg)
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })
	return NewAcpAgent(svc), svc
}

func TestAcpAgentScopeSessionsTurnsAndPending(t *testing.T) {
	// ---- ① 默认 per_chat 与并发上限 ----
	a, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.MaxConcurrentTurns = 4
		c.MaxChatSessions = 3
	})
	assert.Equal(t, "acp", a.Backend())
	assert.True(t, a.UsesPerChatSessions())
	assert.Equal(t, "per_chat", a.EffectiveSessionScope())
	assert.Equal(t, 3, a.EffectiveMaxConcurrentTurns(), "并发上限不得超过 max_chat_sessions")
	assert.Equal(t, "qq:1", a.ScopeKeyFor("qq:1"))
	assert.Equal(t, DirectScopeKey, a.ScopeKeyFor(""))
	assert.Equal(t, "qq:1", a.ChatIDForScope("qq:1"))
	assert.Equal(t, "", a.ChatIDForScope(SharedScopeKey))
	assert.Equal(t, "", a.ChatIDForScope(DirectScopeKey))
	assert.Equal(t, "", a.ChatIDForScope(LegacyPendingKey))

	// shared / dsh_desktop 恒为共享单会话与 1 并发。
	shared, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.SessionScope = "shared"
		c.MaxConcurrentTurns = 8
	})
	assert.False(t, shared.UsesPerChatSessions())
	assert.Equal(t, "shared", shared.EffectiveSessionScope())
	assert.Equal(t, 1, shared.EffectiveMaxConcurrentTurns())
	assert.Equal(t, SharedScopeKey, shared.ScopeKeyFor("qq:1"))
	desktop, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.Connection = "dsh_desktop"
		c.SessionScope = "per_chat"
		c.MaxConcurrentTurns = 8
	})
	assert.False(t, desktop.UsesPerChatSessions())
	assert.Equal(t, SharedScopeKey, desktop.ScopeKeyFor("qq:1"))

	// ---- ② 会话注册表 LRU / 查找 ----
	s1 := a.GetSession("qq:1")
	assert.Same(t, s1, a.GetSession("qq:1"), "重复获取同一 scope 应返回同一会话对象")
	a.BindOpenSession("qq:1", "sid-1")
	a.BindOpenSession("qq:2", "sid-2")
	assert.Equal(t, "sid-2", a.LatestOpenSessionID())
	assert.Equal(t, "sid-1", a.OpenSessionID("qq:1"))
	assert.Equal(t, "", a.OpenSessionID("qq:missing"))
	found := a.FindSessionByID("sid-1")
	require.NotNil(t, found)
	assert.Equal(t, "qq:1", found.ScopeKey)
	assert.Nil(t, a.FindSessionByID(""))
	assert.Nil(t, a.FindSessionByID("nope"))
	// 重新绑定 qq:1 应移动到 LRU 末尾。
	a.BindOpenSession("qq:1", "sid-1b")
	assert.Equal(t, "sid-1b", a.LatestOpenSessionID())
	items := a.OpenSessionItems()
	require.Equal(t, [][2]string{{"qq:2", "sid-2"}, {"qq:1", "sid-1b"}}, items)
	// Replaying 会话查找。
	s1.Lock()
	s1.ReplayingSessionID = "replay-1"
	s1.Unlock()
	assert.Same(t, s1, a.FindReplayingSession("replay-1"))
	assert.Nil(t, a.FindReplayingSession("replay-x"))

	// ActiveScopeKeys 只包含 active 为 true 的会话。
	s2 := a.SessionByScope("qq:2")
	require.NotNil(t, s2)
	s2.Lock()
	s2.Active = true
	s2.Unlock()
	active := a.ActiveScopeKeys()
	_, has2 := active["qq:2"]
	_, has1 := active["qq:1"]
	assert.True(t, has2)
	assert.False(t, has1)

	// ClearOpenBinding 保留回合序号与取消回执。
	s1.Lock()
	s1.TurnSeq = 5
	s1.LastCancelOutcome = [3]any{"tok-old", true, false}
	s1.Unlock()
	s1.ClearOpenBinding()
	s1.Lock()
	assert.Equal(t, "", s1.SessionID)
	assert.Equal(t, 5, s1.TurnSeq)
	assert.Equal(t, [3]any{"tok-old", true, false}, s1.LastCancelOutcome)
	s1.TurnSeq = 0 // 后续回合序号断言从 0 起算
	s1.Unlock()

	// ---- ③ 回合令牌登记 / 清理 / 取消回执 ----
	a.RegisterScopeTurn("qq:1", "tok-1")
	s1.Lock()
	assert.Equal(t, 1, s1.TurnSeq)
	assert.Equal(t, "tok-1", s1.TurnToken)
	assert.Equal(t, "tok-1", s1.LastTurnToken)
	s1.ActiveTaskIDs = map[string]struct{}{"task-a": {}}
	s1.Unlock()
	// 相同 token 不递增序号、不清空已认领任务。
	a.RegisterScopeTurn("qq:1", "tok-1")
	s1.Lock()
	assert.Equal(t, 1, s1.TurnSeq)
	_, kept := s1.ActiveTaskIDs["task-a"]
	assert.True(t, kept)
	s1.Unlock()
	// 新 token 递增序号并重置取消/审批标记与任务认领。
	s1.Lock()
	s1.Cancelling = true
	s1.ApprovalNotified = true
	s1.PromptActiveToken = "tok-1"
	s1.Unlock()
	a.RegisterScopeTurn("qq:1", "tok-2")
	s1.Lock()
	assert.Equal(t, 2, s1.TurnSeq)
	assert.Equal(t, "tok-2", s1.TurnToken)
	assert.False(t, s1.Cancelling)
	assert.False(t, s1.ApprovalNotified)
	assert.Empty(t, s1.ActiveTaskIDs)
	s1.Unlock()
	assert.Equal(t, "tok-2", a.CurrentTurnToken("qq:1"))
	assert.Equal(t, "tok-2", a.LastTurnToken("qq:1"))

	a.ClearScopeTurn("qq:1", "")
	assert.Equal(t, "tok-2", a.CurrentTurnToken("qq:1"), "空 token 不清理")
	s1.Lock()
	s1.PromptActiveToken = "tok-2"
	s1.Unlock()
	a.ClearScopeTurn("qq:1", "tok-2")
	s1.Lock()
	assert.Equal(t, "", s1.TurnToken)
	assert.Equal(t, "", s1.PromptActiveToken)
	assert.Equal(t, "tok-2", s1.LastTurnToken)
	assert.False(t, s1.Cancelling)
	s1.Unlock()

	// MarkScopeCancelling 只有存在当前回合时才置 cancelling。
	a.RegisterScopeTurn("qq:1", "tok-3")
	a.MarkScopeCancelling("qq:1")
	s1.Lock()
	assert.True(t, s1.Cancelling)
	s1.Unlock()
	a.ClearScopeTurn("qq:1", "tok-3")
	a.MarkScopeCancelling("qq:1")
	s1.Lock()
	assert.False(t, s1.Cancelling)
	s1.Unlock()

	a.RecordTurnCancelResult("qq:1", "tok-c", false, true)
	ack, detached := a.ReadTurnCancelOutcome("tok-c")
	assert.False(t, ack)
	assert.True(t, detached)
	ack, detached = a.ReadTurnCancelOutcome("")
	assert.True(t, ack)
	assert.False(t, detached)
	ack, detached = a.ReadTurnCancelOutcome("unknown")
	assert.True(t, ack)
	assert.False(t, detached)

	s1.Lock()
	s1.TurnToken = "tok-claim"
	s1.ActiveTaskIDs = map[string]struct{}{"x": {}, "y": {}}
	s1.Unlock()
	claimed := a.TurnClaimedTaskIDs("tok-claim")
	assert.Contains(t, claimed, "x")
	assert.Contains(t, claimed, "y")
	assert.Empty(t, a.TurnClaimedTaskIDs(""))
	assert.Empty(t, a.TurnClaimedTaskIDs("missing"))

	// ---- ④ Pending / ExternalSessionID / 活动信号 ----
	assert.Nil(t, a.Pending())
	a.setPendingTurn("qq:1", map[string]any{"chat_id": "qq:1", "input_ids": []any{"t1"}})
	a.setPendingTurn("qq:2", map[string]any{"chat_id": "qq:2", "input_ids": []any{"t2"}})
	pending := a.Pending()
	require.NotNil(t, pending)
	assert.Equal(t, "qq:1", pending["chat_id"], "Pending 返回最早插入的待处理回合")
	pending["chat_id"] = "mutated"
	assert.Equal(t, "qq:1", a.Pending()["chat_id"], "Pending 应返回快照")
	assert.Equal(t, "qq:1", a.PendingTurnChatID("qq:1"))
	assert.Equal(t, "", a.PendingTurnChatID("missing"))
	popped := a.popPendingTurn("qq:1")
	require.NotNil(t, popped)
	assert.Equal(t, "qq:1", popped["chat_id"])
	assert.Equal(t, "qq:2", a.Pending()["chat_id"])

	a.backendState["session_id"] = "legacy-sid"
	assert.Equal(t, "legacy-sid", a.ExternalSessionID())
	a.connectedSID = "connected-sid"
	assert.Equal(t, "connected-sid", a.ExternalSessionID(), "当前连接会话优先于持久化遗留会话")
	assert.True(t, a.HasLegacySharedSession())
	a.SessionByScope("qq:2").Lock()
	a.SessionByScope("qq:2").Active = false
	a.SessionByScope("qq:2").Unlock()
	a.connectedSID = ""

	a.turnChats["qq:1"] = []string{"qq:1", "qq:9"}
	chats := a.ActiveTurnChats("qq:1")
	assert.Equal(t, []string{"qq:1", "qq:9"}, chats)
	chats[0] = "changed"
	assert.Equal(t, []string{"qq:1", "qq:9"}, a.ActiveTurnChats("qq:1"))

	event := NewActivityEvent()
	s1.Lock()
	s1.ActivityEvent = event
	s1.Unlock()
	activitySignal := event.Wait()
	a.PulsePromptActivity("qq:1")
	select {
	case <-activitySignal:
	case <-time.After(time.Second):
		t.Fatal("PulsePromptActivity 应触发活动事件")
	}

	// ---- ⑤ tracker state 聚合 ----
	a.tracker.MarkRunning("qq:1", "qq:1", []string{"task-x"}, nil)
	assert.Equal(t, ScopeStateThinking, a.State())
}

func TestAcpAgentEnqueuePersistenceAndCancel(t *testing.T) {
	a, svc := newTestAcpAgent(t, nil)
	require.NoError(t, a.Load())
	assert.Empty(t, a.inboxSnapshot())
	assert.Nil(t, a.tracker.FindTask("missing"))

	// 无效图片拒绝入队。
	_, err := a.Enqueue("bad-image", []*message.ImageComponent{{ByteComponent: message.ByteComponent{BinaryData: []byte("not-image")}}},
		"user", "chat-bad", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "无法识别的图片格式")

	// 正常入队（带合法 PNG 头图片）。
	pngHeader := []byte("\x89PNG\r\n\x1a\npayload")
	id1, err := a.Enqueue("hello", []*message.ImageComponent{{ByteComponent: message.ByteComponent{BinaryData: pngHeader}}},
		"user", "chat-A", "")
	require.NoError(t, err)
	require.NotEmpty(t, id1)
	select {
	case <-svc.WakeChan():
	case <-time.After(time.Second):
		t.Fatal("入队应唤醒服务队列")
	}
	statePath := a.StatePath()
	_, statErr := os.Stat(statePath)
	require.NoError(t, statErr, "入队必须先落盘 state.json")
	stateMap, exists, err := readJSONMapIfExists(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	inboxStored := toMapSlice(stateMap["inbox"])
	require.Len(t, inboxStored, 1)
	assert.Equal(t, id1, inboxStored[0]["id"])
	assert.Equal(t, "chat-A", inboxStored[0]["reply_to"])
	assert.Equal(t, "chat-A", inboxStored[0]["scope_key"])
	recordMap, _ := stateMap["inbox"].([]any)[0].(map[string]any)
	_ = recordMap
	items := toMapSlice(inboxStored[0]["items"])
	require.Len(t, items, 1)
	parts := toMapSlice(items[0]["parts"])
	require.Len(t, parts, 2)
	assert.Equal(t, "text", parts[0]["type"])
	assert.Equal(t, "hello", parts[0]["text"])
	assert.Equal(t, "image", parts[1]["type"])
	assert.NotEmpty(t, parts[1]["image_file"])
	_, imgErr := os.Stat(filepath.Join(a.history.Root(), "images", stringValueOrEmpty(parts[1]["image_file"])))
	assert.NoError(t, imgErr, "图片应写入 history.root/images")

	task1 := a.tracker.FindTask(id1)
	require.NotNil(t, task1)
	assert.Equal(t, TaskStatusQueued, task1.Status)
	assert.Equal(t, "chat-A", task1.ScopeKey)
	assert.Equal(t, "chat-A", task1.ChatID)

	// 第二个聊天入队；第三个显式 scope_key（per_chat 生效）。
	id2, err := a.Enqueue("second", nil, "user", "chat-B", "")
	require.NoError(t, err)
	id3, err := a.Enqueue("system task", nil, "system", "chat-C", "explicit-scope")
	require.NoError(t, err)
	snapshot := a.inboxSnapshot()
	require.Len(t, snapshot, 3)
	assert.Equal(t, "explicit-scope", snapshot[2]["scope_key"])
	require.NotNil(t, a.tracker.FindTask(id3))
	assert.Equal(t, "explicit-scope", a.tracker.FindTask(id3).ScopeKey)

	// SelectNextRunnableBatch：busy chat-A 时跳过并选择 chat-B。
	scope, batch, ok := a.SelectNextRunnableBatch(map[string]struct{}{"chat-A": {}})
	require.True(t, ok)
	assert.Equal(t, "chat-B", scope)
	require.Len(t, batch, 1)
	assert.Equal(t, id2, batch[0]["id"])
	scope, batch, ok = a.SelectNextRunnableBatch(nil)
	require.True(t, ok)
	assert.Equal(t, "chat-A", scope)
	require.Len(t, batch, 1)
	assert.Equal(t, id1, batch[0]["id"])
	_, _, ok = a.SelectNextRunnableBatch(map[string]struct{}{"chat-A": {}, "chat-B": {}, "explicit-scope": {}})
	assert.False(t, ok)

	// RemoveUnclaimedBatch 移除指定任务并标 cancelled，保留其他任务。
	removed := a.RemoveUnclaimedBatch([]string{id2, id3, "missing", ""})
	assert.ElementsMatch(t, []string{id2, id3}, removed)
	assert.Equal(t, TaskStatusCancelled, a.tracker.FindTask(id2).Status)
	assert.Equal(t, TaskStatusCancelled, a.tracker.FindTask(id3).Status)
	require.Len(t, a.inboxSnapshot(), 1)
	assert.Equal(t, id1, a.inboxSnapshot()[0]["id"])

	// PopQueuedTask：非本聊天拒绝；匹配时移除并标记 cancelled。
	wrongChat := "chat-WRONG"
	_, err = a.PopQueuedTask(id1, &wrongChat)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "只能取消当前聊天发起的任务")
	assert.Len(t, a.inboxSnapshot(), 1)
	rightChat := "chat-A"
	result, err := a.PopQueuedTask(id1, &rightChat)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, true, result["cancelled"])
	assert.Equal(t, "queued", result["stage"])
	assert.Equal(t, id1, result["task_id"])
	assert.Equal(t, "chat-A", result["scope_key"])
	assert.Equal(t, "chat-A", result["chat_id"])
	assert.Empty(t, a.inboxSnapshot())
	assert.Equal(t, TaskStatusCancelled, a.tracker.FindTask(id1).Status)
	// 不存在任务返回 nil,nil。
	result, err = a.PopQueuedTask("missing", nil)
	require.NoError(t, err)
	assert.Nil(t, result)

	// CancelQueued：删除并落盘；未知任务返回 nil。
	id4, err := a.Enqueue("to cancel", nil, "user", "chat-D", "")
	require.NoError(t, err)
	stateMap, _, _ = readJSONMapIfExists(statePath)
	require.Len(t, toMapSlice(stateMap["inbox"]), 1)
	result, err = a.CancelQueued(id4, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, id4, result["task_id"])
	stateMap, _, _ = readJSONMapIfExists(statePath)
	assert.Empty(t, toMapSlice(stateMap["inbox"]))
	result, err = a.CancelQueued("unknown", nil)
	require.NoError(t, err)
	assert.Nil(t, result)

	// RetractEnqueue：只撤回磁盘上的队尾任务。
	id5, err := a.Enqueue("persist me", nil, "user", "chat-P", "")
	require.NoError(t, err)
	require.NoError(t, a.RetractEnqueue(id5))
	stateMap, _, _ = readJSONMapIfExists(statePath)
	assert.Empty(t, toMapSlice(stateMap["inbox"]))
	// 真实流程中 retract 发生在 inbox 追加前；这里同步清空内存队列以匹配该状态。
	a.mu.Lock()
	a.inbox = []map[string]any{}
	a.mu.Unlock()
	// 重新入队一条用于 Load 恢复验证。
	id6, err := a.Enqueue("survive restart", nil, "user", "chat-P", "")
	require.NoError(t, err)

	// SaveRollbackBestEffort 成功返回 true。
	assert.True(t, a.SaveRollbackBestEffort(1))

	// 新实例 Load 恢复 inbox、tracker 任务与 scope。
	a2 := NewAcpAgent(a.service)
	require.NoError(t, a2.Load())
	snap2 := a2.inboxSnapshot()
	require.Len(t, snap2, 1)
	assert.Equal(t, id6, snap2[0]["id"])
	restored := a2.tracker.FindTask(id6)
	require.NotNil(t, restored)
	assert.Equal(t, TaskStatusQueued, restored.Status)
	assert.Equal(t, "chat-P", restored.ScopeKey)
	assert.Equal(t, "survive restart", restored.Summary)

	// ---- 遗留 pending / legacy shared session 恢复 ----
	legacyAgent, _ := newTestAcpAgent(t, nil)
	legacyState := map[string]any{
		"inbox": []any{},
		"backends": map[string]any{
			"acp": map[string]any{
				"pending":       map[string]any{"chat_id": "legacy-chat"},
				"pending_turns": map[string]any{},
				"backend_state": map[string]any{"session_id": "legacy-sid"},
			},
		},
	}
	require.NoError(t, writeJSONMap(legacyAgent.StatePath(), legacyState))
	require.NoError(t, legacyAgent.Load())
	legacyPending := legacyAgent.Pending()
	require.NotNil(t, legacyPending)
	assert.Equal(t, "legacy-chat", legacyPending["chat_id"])
	assert.True(t, legacyAgent.HasLegacySharedSession())
	bound := legacyAgent.tracker.BoundSessionID(SharedScopeKey)
	require.NotNil(t, bound)
	assert.Equal(t, "legacy-sid", *bound)

	// pending_turns 存在时优先于 legacy pending。
	turnsAgent, _ := newTestAcpAgent(t, nil)
	turnsState := map[string]any{
		"inbox": []any{},
		"backends": map[string]any{
			"acp": map[string]any{
				"pending": map[string]any{"chat_id": "legacy-chat"},
				"pending_turns": map[string]any{
					"b-scope": map[string]any{"chat_id": "b-chat"},
					"a-scope": map[string]any{"chat_id": "a-chat"},
				},
				"backend_state": map[string]any{"sessions": map[string]any{}},
			},
		},
	}
	require.NoError(t, writeJSONMap(turnsAgent.StatePath(), turnsState))
	require.NoError(t, turnsAgent.Load())
	p := turnsAgent.Pending()
	require.NotNil(t, p)
	assert.Equal(t, "a-chat", p["chat_id"], "加载时 pending 顺序确定（按键排序）")
	assert.False(t, turnsAgent.HasLegacySharedSession())

	// 损坏的 state.json 应返回错误。
	badAgent, _ := newTestAcpAgent(t, nil)
	require.NoError(t, os.WriteFile(badAgent.StatePath(), []byte("{not json"), 0o644))
	require.Error(t, badAgent.Load())
	missingInbox, _ := newTestAcpAgent(t, nil)
	require.NoError(t, writeJSONMap(missingInbox.StatePath(), map[string]any{"backends": map[string]any{}}))
	err = missingInbox.Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "缺少 inbox/backends")
}

func TestAcpAgentControlsPermissionsAndDetach(t *testing.T) {
	a, _ := newTestAcpAgent(t, func(c *config.AgentConfig) {
		c.ACPRemoteCwd = "/srv/remote"
	})

	// ---- ① ApplyControlPayload 各分支 ----
	// 仅 top currentModeId ⇒ 创建单模式列表。
	a.ApplyControlPayload("s", map[string]any{"currentModeId": " plan "}, "", "", nil)
	modes := a.tracker.GetSessionModes("s")
	require.NotNil(t, modes)
	assert.Equal(t, "plan", modes["current_mode_id"])

	// modes 字典缺少 currentModeId 时由 top currentModeId 补齐。
	a.ApplyControlPayload("s", map[string]any{
		"currentModeId": "act",
		"modes": map[string]any{
			"currentModeId":  "",
			"availableModes": []any{map[string]any{"id": "act", "name": "Act"}, map[string]any{"id": "plan", "name": "Plan"}},
		},
	}, "", "", nil)
	modes = a.tracker.GetSessionModes("s")
	require.NotNil(t, modes)
	assert.Equal(t, "act", modes["current_mode_id"])
	assert.Len(t, modes["available_modes"], 2)

	// configOptions 列表写回。
	a.ApplyControlPayload("s", map[string]any{
		"configOptions": []any{
			map[string]any{"id": "thinking", "type": "boolean", "name": "Thinking", "currentValue": false},
		},
	}, "", "", nil)
	opts := a.tracker.GetSessionConfigOptions("s")
	require.Len(t, opts, 1)
	assert.Equal(t, "thinking", opts[0]["id"])
	assert.Equal(t, false, opts[0]["current_value"])

	// 标量响应 + fallback scalar 仅更新已存在选项。
	a.ApplyControlPayload("s", map[string]any{"currentValue": true}, "plan", "thinking", true)
	opts = a.tracker.GetSessionConfigOptions("s")
	require.Len(t, opts, 1)
	assert.Equal(t, true, opts[0]["current_value"])
	assert.Equal(t, "plan", a.tracker.GetSessionModes("s")["current_mode_id"])

	// 非 dict 载荷使用 fallback 模式与配置默认值。
	a.ApplyControlPayload("s2", nil, "fallback-mode", "thinking", false)
	assert.Equal(t, "fallback-mode", a.tracker.GetSessionModes("s2")["current_mode_id"])

	// 配置值非 str/bool 时回退 fallback 默认值。
	a.tracker.SetSessionConfigOptions("s3", []any{map[string]any{"id": "thinking", "type": "boolean", "name": "Thinking", "currentValue": true}})
	a.ApplyControlPayload("s3", map[string]any{"currentValue": 123}, "", "thinking", false)
	assert.Equal(t, false, a.tracker.GetSessionConfigOptions("s3")[0]["current_value"])

	// ---- ② 权限 host 基本属性 ----
	assert.Equal(t, a.config.ACPPermissionPolicy, a.PermissionPolicy())
	assert.True(t, a.RemoteWorkspace())
	assert.Equal(t, filepath.Clean(a.config.ACPCwd), a.WorkspaceCwd())
	assert.Equal(t, "", a.RemoteCwd())
	a.remoteCwd = "/remote/real"
	assert.Equal(t, "/remote/real", a.RemoteCwd())

	// ---- ③ set_session_mode / set_session_config 请求与状态刷新 ----
	conn, server := newScriptedACPPair(t, func(req *RPCRequest) scriptedReply {
		switch req.Method {
		case "session/set_mode":
			return scriptedReply{result: map[string]any{
				"currentModeId": "act",
				"modes": map[string]any{
					"currentModeId":  "act",
					"availableModes": []any{map[string]any{"id": "act", "name": "Act"}, map[string]any{"id": "plan", "name": "Plan"}},
				},
			}}
		case MethodSetConfigOption:
			return scriptedReply{result: map[string]any{"currentValue": true}}
		default:
			return scriptedReply{errCode: CodeMethodNotFound}
		}
	})
	a.SetConnection(conn)
	// 尚未建立活动会话 ⇒ 报错。
	_, err := a.SetSessionMode(context.Background(), "chat-1", "plan")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "尚未建立活动的外部 ACP 会话")
	_, err = a.SetSessionConfig(context.Background(), "chat-1", "thinking", true)
	require.Error(t, err)

	a.BindOpenSession("chat-1", "sid-1")
	// 预置 thinking 配置选项用于标量更新验证。
	a.tracker.SetSessionConfigOptions("chat-1", []any{
		map[string]any{"id": "thinking", "type": "boolean", "name": "Thinking", "currentValue": false},
	})

	result, err := a.SetSessionMode(context.Background(), "chat-1", "plan")
	require.NoError(t, err)
	assert.Equal(t, true, result["updated"])
	assert.Equal(t, "chat-1", result["scope_key"])
	assert.Equal(t, "chat-1", result["chat_id"])
	assert.Equal(t, "sid-1", result["session_id"])
	assert.Equal(t, "act", result["mode_id"], "以 tracker 实际生效模式为准")
	assert.Equal(t, "act", a.tracker.GetSessionModes("chat-1")["current_mode_id"])
	modeParams := server.lastParams(t, "session/set_mode")
	assert.Equal(t, "sid-1", modeParams["sessionId"])
	assert.Equal(t, "plan", modeParams["modeId"])

	result, err = a.SetSessionConfig(context.Background(), "chat-1", "thinking", true)
	require.NoError(t, err)
	assert.Equal(t, true, result["updated"])
	assert.Equal(t, "sid-1", result["session_id"])
	assert.Equal(t, "thinking", result["config_id"])
	assert.Equal(t, true, result["value"])
	assert.Equal(t, true, a.tracker.GetSessionConfigOptions("chat-1")[0]["current_value"])
	cfgParams := server.lastParams(t, MethodSetConfigOption)
	assert.Equal(t, "sid-1", cfgParams["sessionId"])
	assert.Equal(t, "thinking", cfgParams["configId"])
	assert.Equal(t, true, cfgParams["value"])
	assert.Equal(t, "boolean", cfgParams["type"])
	modeID, hasMode := result["mode_id"]
	assert.True(t, hasMode)
	assert.Equal(t, "act", modeID)

	// 连接失败 ⇒ 拒绝控制。
	_ = conn.Close()
	_, err = a.SetSessionMode(context.Background(), "chat-1", "plan")
	require.Error(t, err)

	// ---- ④ DeliveryHost 接口与 DetachAbandonedSession ----
	a.SetConnection(nil)
	assert.True(t, a.ConnectionMatches(nil))
	otherConn := NewConnection(nil, ConnectionOptions{Timeout: time.Second})
	t.Cleanup(func() { _ = otherConn.Close() })
	assert.False(t, a.ConnectionMatches(otherConn))
	a.SetConnection(otherConn)
	assert.True(t, a.ConnectionMatches(otherConn))
	assert.Equal(t, otherConn, a.CurrentConnection().(*Connection))
	a.SetConnection(nil)

	// ActiveTurn / ActiveTurnChats 快照。
	turn := &AcpActiveTurn{TaskDone: false}
	a.mu.Lock()
	a.activeTurns["chat-1"] = turn
	a.mu.Unlock()
	assert.Same(t, turn, a.ActiveTurn("chat-1"))
	a.turnChats["chat-1"] = []string{"chat-1"}
	assert.Equal(t, []string{"chat-1"}, a.ActiveTurnChats("chat-1"))

	// 准备 latest open session 列表：绑定第二个 scope。
	a.BindOpenSession("chat-2", "sid-2")
	a.SetConnection(otherConn)
	a.mu.Lock()
	a.connectedSID = "sid-1"
	a.mu.Unlock()
	session1 := a.SessionByScope("chat-1")
	require.NotNil(t, session1)
	a.tracker.BindSession("chat-1", nil, "chat-1")
	a.tracker.SetSessionModes("chat-1", map[string]any{"currentModeId": "act", "availableModes": []any{map[string]any{"id": "act", "name": "Act"}}})

	// 后端持久化状态中带 session_id 与 policy，摘除后都应删除。
	a.mu.Lock()
	a.backendState["sessions"] = map[string]any{
		"chat-1": map[string]any{"session_id": "sid-1", "policy": "x"},
	}
	a.mu.Unlock()
	a.DetachAbandonedSession("chat-1", "sid-1")
	assert.True(t, a.IsSessionAbandoned("sid-1"))
	session1.Lock()
	assert.Equal(t, "", session1.SessionID)
	session1.Unlock()
	entry := a.SessionRecord("chat-1")
	_, stillHasSID := entry["session_id"]
	_, stillHasPolicy := entry["policy"]
	assert.False(t, stillHasSID)
	assert.False(t, stillHasPolicy)
	assert.Equal(t, "sid-2", a.ConnectedSessionIDForTest())
	bound1 := a.tracker.BoundSessionID("chat-1")
	assert.Nil(t, bound1)
	assert.Nil(t, a.tracker.GetSessionModes("chat-1"))
	// 摘除后的会话不参与 FindSessionByID。
	assert.Nil(t, a.FindSessionByID("sid-1"))

	// shared scope 摘除走顶层 backend_state。
	sharedAgent, _ := newTestAcpAgent(t, func(c *config.AgentConfig) { c.SessionScope = "shared" })
	sharedAgent.BindOpenSession(SharedScopeKey, "sid-shared")
	sharedAgent.mu.Lock()
	sharedAgent.backendState["session_id"] = "sid-shared"
	sharedAgent.backendState["policy"] = "x"
	sharedAgent.mu.Unlock()
	sharedAgent.DetachAbandonedSession(SharedScopeKey, "sid-shared")
	_, hasTopSID := sharedAgent.backendState["session_id"]
	assert.False(t, hasTopSID)
	assert.True(t, sharedAgent.IsSessionAbandoned("sid-shared"))

	// 权限控制器委托：写守卫在回合有效时放行，取消后拒绝。
	a.RegisterScopeTurn("chat-2", "tok-guard")
	guard := a.MakePermissionWriteGuard(map[string]any{"sessionId": "sid-2"})
	assert.True(t, guard(map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow"}}))
	assert.True(t, guard(map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}), "非 selected 响应直接放行不改写")
	// MarkScopeCancelling 后同一回合守卫应拒绝 selected。
	a.MarkScopeCancelling("chat-2")
	assert.False(t, guard(map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow"}}))
	// ToolCall 记录委托。
	merged := a.RecordTrackedToolCall("sid-2", map[string]any{"toolCallId": "call-1", "title": "edit", "rawInput": map[string]any{"path": "a.txt"}})
	assert.Equal(t, "call-1", merged["toolCallId"])

}

// ConnectedSessionIDForTest 暴露测试需要的当前连接会话 ID（非导出字段读取）。
func (a *AcpAgent) ConnectedSessionIDForTest() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connectedSID
}
