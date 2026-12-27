package messageservice

// 消息服务的单元测试（messageservice.go）。
//
// 覆盖三件容易出错的事：
//   - EnsureSession 必须幂等且**并发安全**（「确保存在」最经典的坑是先查后插）；
//   - CountMessages 的过滤口径必须和 FindMessages 一致（否则列表与计数对不上）；
//   - 可读行格式化与未读分隔符。

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/db"
)

// newTestDB 建立一个临时数据库。
func newTestDB(t *testing.T) {
	t.Helper()
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "messages.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
}

// testMessage 造一条会话消息。
func testMessage(id, sessionID, text string, isCommand bool) *datamodel.SessionMessage {
	accountID := "bot-account"
	processed := text
	return &datamodel.SessionMessage{
		MessageID:          id,
		Timestamp:          time.Now(),
		Platform:           "test",
		AccountID:          &accountID,
		MessageInfo:        datamodel.MessageInfo{UserInfo: datamodel.UserInfo{UserID: "u1", UserNickname: "小明"}},
		SessionID:          sessionID,
		IsCommand:          isCommand,
		ProcessedPlainText: &processed,
	}
}

// countSessions 统计某个 session_id 的会话行数。
func countSessions(t *testing.T, sessionID string) int64 {
	t.Helper()
	gdb, err := db.Get()
	require.NoError(t, err)
	var n int64
	require.NoError(t, gdb.Model(&db.ChatSession{}).Where("session_id = ?", sessionID).Count(&n).Error)
	return n
}

// TestEnsureSessionIsIdempotent 验证重复调用不会重复建档、也不会报错。
func TestEnsureSessionIsIdempotent(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	msg := testMessage("m1", "sess-1", "你好", false)

	require.NoError(t, EnsureSession(ctx, msg))
	require.NoError(t, EnsureSession(ctx, msg))
	require.NoError(t, EnsureSession(ctx, msg))

	assert.Equal(t, int64(1), countSessions(t, "sess-1"), "同一会话只应有一行")
}

// TestEnsureSessionConcurrent 验证并发调用不会撞唯一索引。
//
// 「先查后插」在并发下会让后到的那个拿到 UNIQUE constraint failed；
// 这是典型的 TOCTOU，必须能扛住并发。
func TestEnsureSessionConcurrent(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	msg := testMessage("m1", "sess-race", "你好", false)

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = EnsureSession(ctx, msg)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		assert.NoError(t, err, "并发调用 #%d 不应报错", i)
	}
	assert.Equal(t, int64(1), countSessions(t, "sess-race"), "并发建档后只应有一行")
}

// TestEnsureSessionNil 验证空会话被拒绝而不是 panic。
func TestEnsureSessionNil(t *testing.T) {
	newTestDB(t)
	assert.Error(t, EnsureSession(context.Background(), nil))
}

// TestCountMessagesMatchesFindMessages 验证计数与列表的过滤口径一致。
func TestCountMessagesMatchesFindMessages(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()

	require.NoError(t, SaveMessage(ctx, testMessage("m1", "sess-a", "普通消息", false)))
	require.NoError(t, SaveMessage(ctx, testMessage("m2", "sess-a", "命令消息", true)))
	require.NoError(t, SaveMessage(ctx, testMessage("m3", "sess-b", "别的会话", false)))

	cases := []struct {
		name string
		opts FindOptions
	}{
		{"全部", FindOptions{}},
		{"按会话", FindOptions{SessionID: "sess-a"}},
		{"按消息 ID", FindOptions{MessageID: "m1"}},
		{"过滤命令", FindOptions{FilterCommand: true}},
		{"过滤机器人", FindOptions{FilterBot: true}},
		{"会话+过滤命令", FindOptions{SessionID: "sess-a", FilterCommand: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rows, err := FindMessages(ctx, c.opts)
			require.NoError(t, err)
			count, err := CountMessages(ctx, c.opts)
			require.NoError(t, err)
			assert.Equal(t, int64(len(rows)), count, "计数必须与列表条数一致")
		})
	}
}

// TestBuildReadableLine 验证可读行的格式化。
func TestBuildReadableLine(t *testing.T) {
	text := "今天天气不错"
	msg := db.Message{
		MessageID:          "m1",
		UserID:             "u1",
		UserNickname:       "小明",
		Timestamp:          time.Date(2026, 11, 12, 9, 30, 0, 0, time.Local),
		ProcessedPlainText: &text,
	}

	line := BuildReadableLine(msg, ReadableLineOptions{})
	assert.Equal(t, "小明说：今天天气不错", line)

	line = BuildReadableLine(msg, ReadableLineOptions{TimestampMode: "normal", ShowMessageID: true})
	assert.Contains(t, line, "[2026-11-12 09:30:00]")
	assert.Contains(t, line, "[消息ID: m1]")
	assert.Contains(t, line, "小明说：")
}

// TestBuildReadableLineReplacesBotName 验证机器人名被替换成「你」。
//
// 注意替换只作用于**正文**，不作用于说话人前缀（前缀是消息发送者，不是机器人）。
func TestBuildReadableLineReplacesBotName(t *testing.T) {
	text := "小助手，今天天气不错"
	msg := db.Message{
		UserID:             "u1",
		UserNickname:       "小明",
		ProcessedPlainText: &text,
	}
	line := BuildReadableLine(msg, ReadableLineOptions{ReplaceBotName: true, BotNickname: "小助手"})
	assert.Equal(t, "小明说：你，今天天气不错", line)
}

// TestBuildReadableMessagesUnreadMark 验证未读分隔符只出现一次。
func TestBuildReadableMessagesUnreadMark(t *testing.T) {
	mk := func(id string, ts time.Time, text string) db.Message {
		t := text
		return db.Message{MessageID: id, UserID: "u1", UserNickname: "小明", Timestamp: ts, ProcessedPlainText: &t}
	}
	base := time.Date(2026, 11, 12, 9, 0, 0, 0, time.Local)
	readMark := base.Add(time.Minute)
	msgs := []db.Message{
		mk("m3", base.Add(3*time.Minute), "第三条"),
		mk("m2", base.Add(2*time.Minute), "第二条"),
		mk("m1", base.Add(time.Minute), "第一条"),
	}
	out := BuildReadableMessages(msgs, ReadableLineOptions{}, readMark, false)
	assert.Equal(t, 1, strings.Count(out, "以上消息是你已经看过"), "分隔符只应出现一次")
	assert.Contains(t, out, "第三条")
}

// TestSaveMessageRejectsNil 验证空消息被拒绝。
func TestSaveMessageRejectsNil(t *testing.T) {
	newTestDB(t)
	err := SaveMessage(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "消息")
}
