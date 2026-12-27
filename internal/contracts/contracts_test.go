package contracts

// 跨包契约数据结构的单元测试（contracts.go）。
//
// 这些结构会跨包边界传递（写入方 → 记忆内核 → 持久化 → 注入层），
// 序列化结果必须**稳定**：字段改名或 tag 变动会静默破坏
// 已落库的数据与已持久化的插件通信载荷。

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMemoryRecordRoundTrip 验证写入记忆记录的 JSON 往返。
func TestMemoryRecordRoundTrip(t *testing.T) {
	rec := MemoryRecord{
		SessionID: "s1",
		Platform:  "qq",
		UserID:    "u1",
		GroupID:   "g1",
		Content:   "用户喜欢猫",
		Role:      "user",
		Timestamp: time.Unix(1700000000, 0).UTC(),
		Metadata:  map[string]any{"visibility_scope": "session"},
	}
	data, err := json.Marshal(rec)
	require.NoError(t, err)

	var back MemoryRecord
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, rec.SessionID, back.SessionID)
	assert.Equal(t, rec.Platform, back.Platform)
	assert.Equal(t, rec.UserID, back.UserID)
	assert.Equal(t, rec.GroupID, back.GroupID)
	assert.Equal(t, rec.Content, back.Content)
	assert.Equal(t, rec.Role, back.Role)
	assert.True(t, rec.Timestamp.Equal(back.Timestamp))
	assert.Equal(t, "session", back.Metadata["visibility_scope"])
}

// TestMemoryRecordJSONTags 验证 JSON 字段名稳定。
//
// 字段名一旦变了，**已落库**的数据与**已持久化**的载荷就再也读不出来了。
func TestMemoryRecordJSONTags(t *testing.T) {
	data, err := json.Marshal(MemoryRecord{SessionID: "s", Content: "c"})
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	for _, key := range []string{"session_id", "platform", "user_id", "group_id", "content", "role", "timestamp"} {
		assert.Contains(t, raw, key, "JSON 字段名不能变")
	}
	// metadata 为空时不应出现（omitempty）。
	assert.NotContains(t, raw, "metadata")
}

// TestMemoryHitRoundTrip 验证检索命中的 JSON 往返。
//
// Scope 与 Quotable 是守嘴机制的关键字段：注入层靠它们决定
// 「能不能直接引用」，丢一个字段就可能把私聊原文打到群里。
func TestMemoryHitRoundTrip(t *testing.T) {
	hit := MemoryHit{
		ID:        "note:1",
		Content:   "一条私密记忆",
		Score:     0.75,
		Source:    "memory",
		SessionID: "s1",
		Scope:     "private",
		Quotable:  false,
		Metadata:  map[string]any{"k": "v"},
	}
	data, err := json.Marshal(hit)
	require.NoError(t, err)

	var back MemoryHit
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, hit.ID, back.ID)
	assert.Equal(t, hit.Content, back.Content)
	assert.InDelta(t, hit.Score, back.Score, 1e-9)
	assert.Equal(t, hit.Scope, back.Scope)
	assert.Equal(t, hit.Quotable, back.Quotable)
	assert.Equal(t, hit.SessionID, back.SessionID)
	assert.Equal(t, "v", back.Metadata["k"])
}

// TestMemoryHitQuotableIsAlwaysPresent 验证 quotable 字段总是出现。
//
// 它没有 omitempty：即使为 false 也必须出现在载荷里 ——
// 接收方用「字段缺失」区分不了「不可引用」和「旧版本」。
func TestMemoryHitQuotableIsAlwaysPresent(t *testing.T) {
	data, err := json.Marshal(MemoryHit{ID: "x"})
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	assert.Contains(t, raw, "quotable")
	assert.Equal(t, false, raw["quotable"])
}

// TestSessionRoundTrip 验证会话视图的 JSON 往返。
func TestSessionRoundTrip(t *testing.T) {
	s := Session{
		SessionID:    "s1",
		Platform:     "qq",
		AccountID:    "acc-1",
		Scope:        "group",
		UserID:       "u1",
		UserNickname: "小明",
		UserCardname: "卡名",
		GroupID:      "g1",
		GroupName:    "测试群",
		CreatedAt:    time.Unix(1700000000, 0).UTC(),
		LastActiveAt: time.Unix(1700000100, 0).UTC(),
		IsGroup:      true,
	}
	data, err := json.Marshal(s)
	require.NoError(t, err)

	var back Session
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, s.SessionID, back.SessionID)
	assert.Equal(t, s.UserNickname, back.UserNickname)
	assert.Equal(t, s.UserCardname, back.UserCardname)
	assert.Equal(t, s.GroupName, back.GroupName)
	assert.Equal(t, s.IsGroup, back.IsGroup)
	assert.True(t, s.CreatedAt.Equal(back.CreatedAt))
}

// TestUsageSnapshotRoundTrip 验证用量快照的 JSON 往返。
func TestUsageSnapshotRoundTrip(t *testing.T) {
	snap := UsageSnapshot{
		PromptTokens:     100,
		CompletionTokens: 20,
		TotalTokens:      120,
		Cost:             0.0123,
		TimeCost:         1.5,
	}
	data, err := json.Marshal(snap)
	require.NoError(t, err)

	var back UsageSnapshot
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, snap.PromptTokens, back.PromptTokens)
	assert.Equal(t, snap.CompletionTokens, back.CompletionTokens)
	assert.Equal(t, snap.TotalTokens, back.TotalTokens)
	assert.InDelta(t, snap.Cost, back.Cost, 1e-9)
	assert.InDelta(t, snap.TimeCost, back.TimeCost, 1e-9)
}
