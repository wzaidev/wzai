package agent

// 本文件覆盖 history.py 与 planner_state.py 的 v1.5.0 增量：
//   - AgentHistory：尾部 1000 行加载、不裁剪 rollout 文件、内存上限 + base_index、
//     generation、snapshot_events/events 增量快照与 history_reset；
//   - stream_key 流式片段合并、跨 key 刷写、空 key 立即落盘、0.5s 自动刷写、Flush；
//   - PlannerState：seen 4096 上限、Bind/Unbind、重置取消活动任务；
//   - SelectDeltaV15：systemKeys（稳定历史系统项按内容键）、transientCounts、previousTransient 语义。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/llm"
)

func TestAgentHistoryV15EventsSnapshotAndLoadTail(t *testing.T) {
	root := t.TempDir()
	h := NewAgentHistory(root)
	require.NoError(t, h.Load())
	assert.Equal(t, 0, h.Len())
	assert.Equal(t, 0, h.BaseIndex())
	assert.Equal(t, 0, h.NextIndex())
	gen := h.Generation()
	require.NotEmpty(t, gen)
	events, base, next, reset, eventGen := h.SnapshotEvents(0, "")
	assert.Empty(t, events)
	assert.Equal(t, 0, base)
	assert.Equal(t, 0, next)
	assert.False(t, reset)
	assert.Equal(t, gen, eventGen)
	events, _, _, reset, _ = h.SnapshotEvents(0, "wrong-generation")
	assert.True(t, reset, "代次不匹配应触发 history_reset")
	assert.Empty(t, events)

	// 追加两条记录：第一条带 scope_key/chat_id 与 logical_turn_id；第二条用 reply_to 回退 chat_id。
	rec1 := HistoryRecord{
		ID: "r1", Time: "2026-01-01T00:00:00", Kind: "step",
		ScopeKey: "chat-1", ChatID: "chat-1",
		Items: []HistoryItem{{
			Meta:  map[string]any{"logical_turn_id": "turn-1"},
			Parts: []HistoryPart{{Type: "text", Text: "第一条"}},
		}},
	}
	rec2 := HistoryRecord{
		ID: "r2", Time: "2026-01-01T00:00:01", Kind: "user", ReplyTo: "chat-2",
		Items: []HistoryItem{{
			DisplayKind: "plan",
			PlanEntries: []map[string]any{{"content": "步骤", "status": "completed"}},
			Parts:       []HistoryPart{},
		}},
	}
	require.NoError(t, h.Append(rec1))
	require.NoError(t, h.Append(rec2))
	require.NoError(t, h.Append(rec1)) // 重复 ID 忽略
	assert.Equal(t, 2, h.Len())
	assert.Equal(t, gen, h.Generation())
	assert.Equal(t, 2, h.NextIndex())

	events = h.Events(0)
	require.Len(t, events, 2)
	assert.Equal(t, 0, events[0]["index"])
	assert.Equal(t, "r1", events[0]["id"])
	assert.Equal(t, "step", events[0]["kind"])
	assert.Equal(t, "chat-1", events[0]["scope_key"])
	assert.Equal(t, "chat-1", events[0]["chat_id"])
	items0 := toMapSlice(events[0]["items"])
	require.Len(t, items0, 1)
	assert.Equal(t, "turn-1", items0[0]["logical_turn_id"])
	parts0 := toMapSlice(items0[0]["parts"])
	require.Len(t, parts0, 1)
	assert.Equal(t, "text", parts0[0]["type"])
	assert.Equal(t, "第一条", parts0[0]["text"])
	assert.Equal(t, 1, events[1]["index"])
	assert.Equal(t, "chat-2", events[1]["chat_id"], "chat_id 缺失时回退 reply_to")
	items1 := toMapSlice(events[1]["items"])
	require.Len(t, items1, 1)
	assert.Equal(t, "plan", items1[0]["display_kind"])
	assert.Len(t, toMapSlice(items1[0]["plan_entries"]), 1)
	assert.Equal(t, "logical_turn_id", "logical_turn_id")
	assert.Contains(t, items1[0], "logical_turn_id")

	// 增量快照边界。
	events, base, next, reset, eventGen = h.SnapshotEvents(1, gen)
	require.Len(t, events, 1)
	assert.Equal(t, 1, events[0]["index"])
	assert.Equal(t, 0, base)
	assert.Equal(t, 2, next)
	assert.False(t, reset)
	assert.Equal(t, gen, eventGen)
	events, _, _, reset, _ = h.SnapshotEvents(2, gen)
	assert.False(t, reset)
	assert.Empty(t, events)
	events, _, _, reset, _ = h.SnapshotEvents(3, gen)
	assert.True(t, reset, "游标超过 next 应 history_reset")
	require.Len(t, events, 2, "reset 后返回完整窗口")

	// 新实例 Load：读取尾部记录并生成新代次。
	h2 := NewAgentHistory(root)
	require.NoError(t, h2.Load())
	assert.Equal(t, 2, h2.Len())
	assert.NotEqual(t, gen, h2.Generation())
	assert.Equal(t, 0, h2.BaseIndex())
	loadedEvents := h2.Events(0)
	require.Len(t, loadedEvents, 2)
	assert.Equal(t, "r1", loadedEvents[0]["id"])
	assert.Equal(t, "r2", loadedEvents[1]["id"])
}

func TestAgentHistoryV15StreamMergeFlushAndMemoryLimit(t *testing.T) {
	root := t.TempDir()
	h := NewAgentHistory(root)
	require.NoError(t, h.Load())

	mkChunk := func(id, text string) HistoryRecord {
		return HistoryRecord{
			ID: id, Time: "2026-01-01T00:00:00", Kind: "step",
			Items: []HistoryItem{{
				ItemType: "assistant_message",
				Meta:     map[string]any{"logical_turn_id": "m-1"},
				Parts:    []HistoryPart{{Type: "text", Text: text}},
			}},
		}
	}
	// 同一 stream_key 合并：Flush 前不落盘。
	require.NoError(t, h.AppendStream(mkChunk("c1", "你"), "chat-1:msg:m-1"))
	assert.Equal(t, 0, h.Len(), "流式片段在 Flush 前仅缓冲")
	require.NoError(t, h.AppendStream(mkChunk("c2", "好"), "chat-1:msg:m-1"))
	assert.Equal(t, 0, h.Len())
	require.NoError(t, h.Flush())
	require.Equal(t, 1, h.Len())
	merge := h.Records()[0]
	assert.Equal(t, "c1", merge.ID, "合并后保留首条记录 ID")
	require.Len(t, merge.Items, 1)
	require.Len(t, merge.Items[0].Parts, 1)
	assert.Equal(t, "你好", merge.Items[0].Parts[0].Text)
	rolloutBytes, err := os.ReadFile(filepath.Join(root, "rollout.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, 1, len(strings.Split(strings.TrimSpace(string(rolloutBytes)), "\n")))

	// 切换到不同 stream_key：先刷写前一个挂起片段，再缓冲新 key。
	require.NoError(t, h.AppendStream(mkChunk("c3", "A"), "k1"))
	require.NoError(t, h.AppendStream(mkChunk("c4", "B"), "k2"))
	assert.Equal(t, 2, h.Len(), "切换 stream_key 应刷写前一片段")
	require.NoError(t, h.Flush())
	assert.Equal(t, 3, h.Len())

	// 空 stream_key：先刷写挂起片段，再立即追加。
	require.NoError(t, h.AppendStream(mkChunk("c5", "C"), "k3"))
	require.NoError(t, h.AppendStream(mkChunk("c6", "D"), ""))
	assert.Equal(t, 5, h.Len())
	require.NoError(t, h.Flush())
	assert.Equal(t, 5, h.Len())

	// 自动 0.5s 刷写。
	require.NoError(t, h.AppendStream(mkChunk("c7", "auto"), "k-auto"))
	assert.Equal(t, 5, h.Len())
	waitUntil(t, 2*time.Second, func() bool { return h.Len() == 6 }, "流式片段未在延迟后自动刷写")
	last := h.Records()[len(h.Records())-1]
	assert.Equal(t, "c7", last.ID)
	assert.Equal(t, "auto", last.Items[0].Parts[0].Text)

	// 内存窗口上限 + base_index（文件不裁剪）。
	limitRoot := t.TempDir()
	limitHistory := NewAgentHistory(limitRoot)
	require.NoError(t, limitHistory.Load())
	limitHistory.maxInMemory = 3
	for i := 0; i < 5; i++ {
		record := HistoryRecord{
			ID: "m" + string(rune('a'+i)), Time: "t", Kind: "step",
			Items: []HistoryItem{{Parts: []HistoryPart{{Type: "text", Text: "x"}}}},
		}
		require.NoError(t, limitHistory.Append(record))
	}
	assert.Equal(t, 3, limitHistory.Len())
	assert.Equal(t, 2, limitHistory.BaseIndex())
	assert.Equal(t, 5, limitHistory.NextIndex())
	// 文件未被裁剪：5 条都在 rollout 中。
	linesRaw, err := os.ReadFile(filepath.Join(limitRoot, "rollout.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, 5, len(strings.Split(strings.TrimSpace(string(linesRaw)), "\n")), "v1.5 不裁剪 rollout 文件")
	events := limitHistory.Events(0)
	require.Len(t, events, 3)
	assert.Equal(t, 2, events[0]["index"], "事件下标从 base_index 起算")
	assert.Equal(t, "mc", events[0]["id"])
	events, base, next, reset, _ := limitHistory.SnapshotEvents(1, "")
	assert.True(t, reset, "after 落在裁掉的窗口内应 history_reset")
	assert.Equal(t, 2, base)
	assert.Equal(t, 5, next)
	require.Len(t, events, 3)
	events, _, _, reset, _ = limitHistory.SnapshotEvents(3, "")
	assert.False(t, reset)
	require.Len(t, events, 2)
	assert.Equal(t, 3, events[0]["index"])
	assert.Equal(t, "md", events[0]["id"])

	// 新实例只加载尾部 maxInMemory 条。
	tailHistory := NewAgentHistory(limitRoot)
	tailHistory.maxInMemory = 3
	require.NoError(t, tailHistory.Load())
	assert.Equal(t, 3, tailHistory.Len())
	assert.Equal(t, 0, tailHistory.BaseIndex())
	tailEvents := tailHistory.Events(0)
	require.Len(t, tailEvents, 3)
	assert.Equal(t, "mc", tailEvents[0]["id"])
	assert.Equal(t, "me", tailEvents[2]["id"])
}

func TestPlannerStateV15BindingsBoundSeenAndSelectDelta(t *testing.T) {
	root := t.TempDir()
	state := NewPlannerStateAt(root, "chat-v15")
	err := state.Bind(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "必须在任务中绑定")
	// Bind/Unbind 活动登记。
	canceled := false
	require.NoError(t, state.Bind(func() { canceled = true }))
	plannerActiveMu.Lock()
	_, registered := plannerActiveTasks[state.Path]
	plannerActiveMu.Unlock()
	assert.True(t, registered)
	state.Unbind()
	plannerActiveMu.Lock()
	_, registered = plannerActiveTasks[state.Path]
	plannerActiveMu.Unlock()
	assert.False(t, registered)

	// 保存并重置：活动任务取消函数被调用，文件删除。
	require.NoError(t, state.Save())
	require.NoError(t, state.Bind(func() { canceled = true }))
	require.NoError(t, resetPlannerState(state))
	assert.True(t, canceled)
	_, err = os.Stat(state.Path)
	assert.True(t, os.IsNotExist(err))

	// seen 上限 4096：Load 时裁剪。
	bigSeen := map[string]int{}
	for i := 0; i < MaxPlannerSeenKeys+10; i++ {
		bigSeen[fmtKey(i)] = i + 1
	}
	require.NoError(t, state.ApplyAndSave(func(data *PlannerStateData) {
		data.Seen = bigSeen
	}))
	bounded := NewPlannerStateAt(root, "chat-v15")
	require.NoError(t, bounded.Load())
	assert.Equal(t, MaxPlannerSeenKeys, len(bounded.Data.Seen))
	assert.Contains(t, bounded.Data.Seen, fmtKey(MaxPlannerSeenKeys+9))
	assert.NotContains(t, bounded.Data.Seen, fmtKey(0))
	// SelectDeltaV15 更新后的 seen 同样受上限约束。
	updatedSeen := map[string]int{}
	for i := 0; i < MaxPlannerSeenKeys+5; i++ {
		updatedSeen[fmtKey(i)] = 1
	}
	items := []PlannerItem{{ItemID: "new", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("hello")}}}
	_, updated, _, _ := SelectDeltaV15(items, updatedSeen, nil, nil, nil)
	assert.Equal(t, MaxPlannerSeenKeys, len(updated))

	// SelectDeltaV15：重复内容按次数、transientCounts、systemKeys、previousTransient。
	userItems := []PlannerItem{
		{ItemID: "1", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("在吗")}},
		{ItemID: "2", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("在吗")}},
	}
	delta, seen, systemKeys, transient := SelectDeltaV15(userItems, map[string]int{}, nil, nil, nil)
	assert.Len(t, delta, 2)
	assert.Empty(t, systemKeys)
	userKey := ContentKeyForPlannerItem(userItems[0], false)
	assert.Equal(t, 2, transient[userKey])
	assert.Equal(t, 2, seen[userKey])

	// previousTransient：非历史项以 transient 计数为准（seen 中已有也不跳过重复）。
	delta, _, _, transient = SelectDeltaV15(userItems[:1], map[string]int{userKey: 5}, nil, nil, map[string]int{})
	assert.Len(t, delta, 1, "非历史项应按 previousTransient 判断而不是 seen")
	assert.Equal(t, 1, transient[userKey])

	// 历史系统项：delta 使用带 history_id 的 key，但 systemKeys 使用纯内容 key。
	systemItem := PlannerItem{ItemID: "hist-sys", Role: llm.RoleSystem, Parts: []llm.Part{llm.TextPart("系统提示")}}
	delta, seen, systemKeys, _ = SelectDeltaV15([]PlannerItem{systemItem}, map[string]int{}, nil, []string{"hist-sys"}, nil)
	assert.Len(t, delta, 1)
	require.Len(t, systemKeys, 1)
	contentKey := ContentKeyForPlannerItem(systemItem, false)
	historyKey := ContentKeyForPlannerItem(systemItem, true)
	assert.Equal(t, contentKey, systemKeys[0])
	assert.NotEqual(t, contentKey, historyKey)
	assert.Equal(t, 1, seen[historyKey])
	// 当前系统消息列表使用历史键比较；相同且已见过 ⇒ 不重发，systemKeys 仍返回内容键。
	delta, _, systemKeys2, _ := SelectDeltaV15([]PlannerItem{systemItem}, seen, []string{historyKey}, []string{"hist-sys"}, nil)
	assert.Empty(t, delta)
	assert.Equal(t, []string{contentKey}, systemKeys2)
	// 系统消息变化 ⇒ 即使已见过也重发。
	delta, _, _, _ = SelectDeltaV15([]PlannerItem{systemItem}, seen, []string{"old-key"}, []string{"hist-sys"}, nil)
	assert.Len(t, delta, 1)
}

func fmtKey(i int) string {
	// 固定 6 位便于排序断言。
	digits := "000000"
	s := []byte(digits)
	for pos := len(s) - 1; pos >= 0 && i > 0; pos-- {
		s[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(s)
}
