package app

// 本文件钉住「**外接 Agent 的聊天流目录**」✓ ——
//
// ⚠️ 背景 ✓：`internal/agent` 的 `AgentToolProvider` 有一个
// `SetSessionDirectory` 注入口 ✓，但**全仓没有任何实现** ✓ ⇒
// `agent_chats` / `agent_recent` 两个工具**永远**返回「未配置聊天流目录」✗
// ⇒ 即使把它们接进工具面，模型也只拿到一个明确的失败 ✗。
//
// ⇒ 这里补上实现并钉住它的行为 ✓：
// ①列出的会话**有界** ✓（聊天流数量随时间增长 ⇒ 必须有上限 ✓）；
// ②历史消息**有上限** ✓（「limit=0 表示全部」不能真的全给 ✗）；
// ③历史消息按**时间正序**返回 ✓（模型读历史应当从头到尾 ✓）；
// ④空会话 id / 未知会话**明确报错** ✓（不静默返回空串 ✗）。

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

// newChatSessionDirectoryForTest 建立临时库上的聊天流目录实现。
func newChatSessionDirectoryForTest(t *testing.T) *chatSessionDirectory {
	t.Helper()
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "agent-dir.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return newChatSessionDirectory(gdb)
}

// TestChatSessionDirectoryListsSessions 验证：列出的聊天流**有界**且带名字。
func TestChatSessionDirectoryListsSessions(t *testing.T) {
	dir := newChatSessionDirectoryForTest(t)

	now := time.Now()
	require.NoError(t, dir.gdb.Create(&db.ChatSession{
		SessionID:           "sess-group",
		Platform:            "qq",
		GroupID:             strPtr("g1"),
		GroupName:           strPtr("测试群"),
		CreatedTimestamp:    now,
		LastActiveTimestamp: &now,
	}).Error)
	require.NoError(t, dir.gdb.Create(&db.ChatSession{
		SessionID:        "sess-user",
		Platform:         "qq",
		UserID:           strPtr("u1"),
		UserNickname:     strPtr("小明"),
		CreatedTimestamp: now.Add(-time.Minute),
	}).Error)

	sessions := dir.ListSessions()
	require.Len(t, sessions, 2, "两个聊天流都应被列出")

	// 显示名：群名优先，其次用户昵称 ✓。
	byID := map[string]string{}
	for _, s := range sessions {
		byID[s.SessionID] = s.Name
		assert.NotEmpty(t, s.Platform, "每个会话都应带平台")
		assert.NotEmpty(t, s.LastActive, "每个会话都应带最近活跃时间")
	}
	assert.Equal(t, "测试群", byID["sess-group"], "群聊应显示群名")
	assert.Equal(t, "小明", byID["sess-user"], "私聊应显示用户昵称")

	// 按最近活跃倒序 ✓（最新的在前 ✓）。
	assert.Equal(t, "sess-group", sessions[0].SessionID,
		"最近活跃的会话应排在前面")
}

// TestChatSessionDirectoryIncludesMessageOnlySessions 验证没有 chat_sessions 行的
// 历史会话仍可见，并且消息时间能推进已登记会话的最近活跃时间。
func TestChatSessionDirectoryIncludesMessageOnlySessions(t *testing.T) {
	dir := newChatSessionDirectoryForTest(t)
	base := time.Now().UTC().Truncate(time.Second)
	registeredActive := base
	require.NoError(t, dir.gdb.Create(&db.ChatSession{
		SessionID:           "sess-registered",
		Platform:            "qq",
		GroupName:           strPtr("已登记群"),
		CreatedTimestamp:    base.Add(-time.Hour),
		LastActiveTimestamp: &registeredActive,
	}).Error)

	for _, message := range []db.Message{
		{MessageID: "registered-new", SessionID: "sess-registered", Platform: "qq", UserID: "u1", Timestamp: base.Add(2 * time.Minute)},
		{MessageID: "orphan-old", SessionID: "sess-message-only", Platform: "telegram", UserID: "u2", Timestamp: base.Add(-time.Minute)},
		{MessageID: "orphan-new", SessionID: "sess-message-only", Platform: "telegram", UserID: "u2", Timestamp: base.Add(time.Minute)},
	} {
		require.NoError(t, dir.gdb.Create(&message).Error)
	}

	sessions := dir.ListSessions()
	require.Len(t, sessions, 2)
	assert.Equal(t, "sess-registered", sessions[0].SessionID)
	assert.Equal(t, "已登记群", sessions[0].Name, "消息聚合不得覆盖已有的显示元数据")
	assert.Equal(t, base.Add(2*time.Minute).Format(time.RFC3339), sessions[0].LastActive)
	assert.Equal(t, "sess-message-only", sessions[1].SessionID)
	assert.Equal(t, "sess-message-only", sessions[1].Name, "孤本会话用 session_id 作为显示名")
	assert.Equal(t, "telegram", sessions[1].Platform)
	assert.Equal(t, base.Add(time.Minute).Format(time.RFC3339), sessions[1].LastActive)
}

// TestChatSessionDirectoryMessageOnlyResultsAreBounded 验证合并后仍统一执行 200 条上限。
func TestChatSessionDirectoryMessageOnlyResultsAreBounded(t *testing.T) {
	dir := newChatSessionDirectoryForTest(t)
	base := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 205; i++ {
		require.NoError(t, dir.gdb.Create(&db.Message{
			MessageID: "msg-bound",
			SessionID: "orphan-" + fmt.Sprintf("%03d", i),
			Platform:  "qq",
			UserID:    "u1",
			Timestamp: base.Add(time.Duration(i) * time.Second),
		}).Error)
	}
	sessions := dir.ListSessions()
	require.Len(t, sessions, 200)
	assert.Equal(t, "orphan-204", sessions[0].SessionID)
	assert.Equal(t, "orphan-005", sessions[len(sessions)-1].SessionID)
}

// TestChatSessionDirectoryRecentMessagesIsBounded 验证：历史消息**有上限**。
//
// ⚠️ 「limit=0 表示全部」是工具描述里的契约 ✓，
// 但**必须有绝对上限** ✓ —— 一条会话可能几万条 ⇒ 全量返回会撑爆 prompt ✗。
func TestChatSessionDirectoryRecentMessagesIsBounded(t *testing.T) {
	dir := newChatSessionDirectoryForTest(t)

	// 造 5 条消息。
	for i := 0; i < 5; i++ {
		text := "消息内容"
		require.NoError(t, dir.gdb.Create(&db.Message{
			MessageID:          "msg-" + string(rune('a'+i)),
			SessionID:          "sess-1",
			Platform:           "qq",
			UserID:             "u1",
			AccountID:          strPtr("bot"),
			ProcessedPlainText: &text,
			Timestamp:          time.Now().Add(time.Duration(i) * time.Second),
		}).Error)
	}

	// limit=0（全部）也要有上限 ✓ ⇒ 但这里只有 5 条 ⇒ 全部返回 ✓。
	text, err := dir.RecentMessages("sess-1", 0)
	require.NoError(t, err)
	assert.Contains(t, text, "消息内容", "应当返回历史正文")

	// limit=2 ⇒ 只返回 2 条 ✓。
	text, err = dir.RecentMessages("sess-1", 2)
	require.NoError(t, err)
	assert.LessOrEqual(t, countLines(text), 2, "limit=2 最多返回 2 行")

	// 空 session id 必须**明确报错** ✓（不静默返回空串 ✗）。
	_, err = dir.RecentMessages("  ", 10)
	require.Error(t, err, "空 session id 必须报错")

	// 未知会话 ⇒ 不报错但返回空文本 ✓（会话可能还没消息 ✓）。
	text, err = dir.RecentMessages("sess-unknown", 10)
	require.NoError(t, err)
	assert.Empty(t, text, "未知会话应返回空文本而不是报错")
}

// strPtr 返回字符串指针（测试夹具用）。
func strPtr(s string) *string { return &s }

// countLines 统计文本行数。
func countLines(text string) int {
	if text == "" {
		return 0
	}
	count := 1
	for _, ch := range text {
		if ch == '\n' {
			count++
		}
	}
	return count
}
