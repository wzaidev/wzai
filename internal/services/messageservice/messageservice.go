// Package messageservice 提供消息的保存、查询与格式化。
//
// 对应 Python 版 src/services/message_service.py：
//   - save_message / find_messages / count_messages
//   - build_readable_messages（把消息列表格式化为可读文本）
//   - get_messages_by_time / get_messages_before_time
package messageservice

import (
	"context"
	"fmt"
	"strings"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 日志器。
var log = logger.Get("message_service")

// SaveMessage 把一条 SessionMessage 写入数据库，对应 Python 版 MessageUtils.store_message_to_db。
func SaveMessage(ctx context.Context, msg *datamodel.SessionMessage) error {
	if msg == nil {
		return fmt.Errorf("消息为空")
	}
	gdb, err := db.Get()
	if err != nil {
		return fmt.Errorf("数据库不可用: %w", err)
	}
	record := toDBRecord(msg)
	if err := gdb.WithContext(ctx).Create(&record).Error; err != nil {
		return fmt.Errorf("写入消息失败: %w", err)
	}
	return nil
}

// toDBRecord 把 SessionMessage 转换为数据库记录。
func toDBRecord(msg *datamodel.SessionMessage) db.Message {
	var accountID *string
	if msg.AccountID != nil {
		v := *msg.AccountID
		accountID = &v
	}
	var scope *string
	if msg.Scope != nil {
		v := *msg.Scope
		scope = &v
	}
	var groupID *string
	var groupName *string
	if msg.MessageInfo.GroupInfo != nil {
		gid := msg.MessageInfo.GroupInfo.GroupID
		gname := msg.MessageInfo.GroupInfo.GroupName
		groupID = &gid
		groupName = &gname
	}
	var cardname *string
	if msg.MessageInfo.UserInfo.UserCardname != nil {
		v := *msg.MessageInfo.UserInfo.UserCardname
		cardname = &v
	}
	var replyTo *string
	if msg.ReplyTo != nil {
		v := *msg.ReplyTo
		replyTo = &v
	}
	processedText := ""
	if msg.ProcessedPlainText != nil {
		processedText = *msg.ProcessedPlainText
	}
	receivedAt := msg.ReceivedAt
	return db.Message{
		MessageID:          msg.MessageID,
		Timestamp:          msg.Timestamp,
		ReceivedAt:         receivedAt,
		Platform:           msg.Platform,
		AccountID:          accountID,
		Scope:              scope,
		UserID:             msg.MessageInfo.UserInfo.UserID,
		UserNickname:       msg.MessageInfo.UserInfo.UserNickname,
		UserCardname:       cardname,
		GroupID:            groupID,
		GroupName:          groupName,
		IsMentioned:        msg.IsMentioned,
		IsAt:               msg.IsAt,
		SessionID:          msg.SessionID,
		ReplyTo:            replyTo,
		IsEmoji:            msg.IsEmoji,
		IsPicture:          msg.IsPicture,
		IsCommand:          msg.IsCommand,
		IsNotify:           msg.IsNotify,
		RawContent:         encodeRawContent(msg.RawMessage),
		ProcessedPlainText: &processedText,
	}
}

// FindOptions 控制消息查询。
type FindOptions struct {
	SessionID     string
	MessageID     string
	StartTime     *time.Time
	EndTime       *time.Time
	BeforeTime    *time.Time
	Limit         int
	FilterBot     bool
	FilterCommand bool
}

// FindMessages 按条件查询消息，对应 Python 版 find_messages。
func FindMessages(ctx context.Context, opts FindOptions) ([]db.Message, error) {
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	q := gdb.WithContext(ctx).Model(&db.Message{})
	if opts.SessionID != "" {
		q = q.Where("session_id = ?", opts.SessionID)
	}
	if opts.MessageID != "" {
		q = q.Where("message_id = ?", opts.MessageID)
	}
	statisticsTime := "COALESCE(received_at, timestamp)"
	if opts.StartTime != nil {
		q = q.Where(statisticsTime+" >= ?", *opts.StartTime)
	}
	if opts.EndTime != nil {
		q = q.Where(statisticsTime+" <= ?", *opts.EndTime)
	}
	if opts.BeforeTime != nil {
		q = q.Where(statisticsTime+" < ?", *opts.BeforeTime)
	}
	if opts.FilterBot {
		// 过滤机器人消息：account_id != user_id 的简化判断。
		q = q.Where("user_id != account_id OR account_id IS NULL")
	}
	if opts.FilterCommand {
		q = q.Where("is_command = ?", false)
	}
	q = q.Order("timestamp DESC")
	if opts.Limit > 0 {
		q = q.Limit(opts.Limit)
	}
	var messages []db.Message
	if err := q.Find(&messages).Error; err != nil {
		return nil, err
	}
	return messages, nil
}

// CountMessages 统计消息数量，对应 Python 版 count_messages。
//
// 过滤条件与 FindMessages **保持一致**（Limit 不适用于计数）：
// 之前这里只认 SessionID / StartTime / EndTime，
// 传入 MessageID / BeforeTime / FilterBot / FilterCommand 会被静默忽略，
// 于是「列表过滤后剩 3 条、计数却是 20 条」这种对不上的情况很容易出现。
func CountMessages(ctx context.Context, opts FindOptions) (int64, error) {
	gdb, err := db.Get()
	if err != nil {
		return 0, err
	}
	q := gdb.WithContext(ctx).Model(&db.Message{})
	if opts.SessionID != "" {
		q = q.Where("session_id = ?", opts.SessionID)
	}
	if opts.MessageID != "" {
		q = q.Where("message_id = ?", opts.MessageID)
	}
	statisticsTime := "COALESCE(received_at, timestamp)"
	if opts.StartTime != nil {
		q = q.Where(statisticsTime+" >= ?", *opts.StartTime)
	}
	if opts.EndTime != nil {
		q = q.Where(statisticsTime+" <= ?", *opts.EndTime)
	}
	if opts.BeforeTime != nil {
		q = q.Where(statisticsTime+" < ?", *opts.BeforeTime)
	}
	if opts.FilterBot {
		q = q.Where("user_id != account_id OR account_id IS NULL")
	}
	if opts.FilterCommand {
		q = q.Where("is_command = ?", false)
	}
	var count int64
	if err := q.Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

// GetMessageByID 按消息 ID 查询单条消息，对应 Python 版 get_message_by_id。
func GetMessageByID(ctx context.Context, messageID string, chatID string) (*db.Message, error) {
	opts := FindOptions{MessageID: messageID, Limit: 1}
	if chatID != "" {
		opts.SessionID = chatID
	}
	messages, err := FindMessages(ctx, opts)
	if err != nil {
		return nil, err
	}
	if len(messages) == 0 {
		return nil, db.ErrNotFound
	}
	return &messages[0], nil
}

// ReadableLineOptions 控制可读行格式化。
type ReadableLineOptions struct {
	ReplaceBotName bool
	TimestampMode  string // relative | normal | "" (空表示不输出时间)
	ShowMessageID  bool
	BotNickname    string
}

// BuildReadableLine 把单条消息格式化为可读行，对应 Python 版 _build_readable_line。
func BuildReadableLine(msg db.Message, opts ReadableLineOptions) string {
	plainText := ""
	if msg.ProcessedPlainText != nil {
		plainText = strings.TrimSpace(*msg.ProcessedPlainText)
	}
	if opts.ReplaceBotName && opts.BotNickname != "" {
		plainText = strings.ReplaceAll(plainText, opts.BotNickname, "你")
	}
	userName := msg.UserNickname
	if msg.UserCardname != nil && *msg.UserCardname != "" {
		userName = *msg.UserCardname
	}
	if userName == "" {
		userName = msg.UserID
	}
	var prefix []string
	if opts.TimestampMode != "" {
		prefix = append(prefix, "["+formatTimestamp(msg.Timestamp, opts.TimestampMode)+"]")
	}
	if opts.ShowMessageID {
		prefix = append(prefix, fmt.Sprintf("[消息ID: %s]", msg.MessageID))
	}
	prefix = append(prefix, userName+"说：")
	return strings.Join(prefix, " ") + plainText
}

// BuildReadableMessages 把消息列表格式化为可读文本，对应 Python 版 build_readable_messages。
func BuildReadableMessages(messages []db.Message, opts ReadableLineOptions, readMark time.Time, truncate bool) string {
	var lines []string
	unreadMarkAdded := false
	for _, msg := range messages {
		if !readMark.IsZero() && !unreadMarkAdded && msg.Timestamp.After(readMark) {
			lines = append(lines, "--- 以上消息是你已经看过，请关注以下未读的新消息 ---")
			unreadMarkAdded = true
		}
		line := BuildReadableLine(msg, opts)
		if truncate && len([]rune(line)) > 200 {
			line = string([]rune(line)[:200]) + "......（内容太长了）"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// formatTimestamp 格式化时间戳。
func formatTimestamp(t time.Time, mode string) string {
	switch mode {
	case "normal":
		return t.Format("2006-01-02 15:04:05")
	case "normal_no_ymd":
		return t.Format("15:04:05")
	default:
		// relative：简化为 HH:MM。
		return t.Format("15:04")
	}
}

// StoreToolRecord 存储工具调用记录，对应 Python 版 store_tool_info。
func StoreToolRecord(ctx context.Context, sessionID, toolID, toolName, toolReasoning string, toolData string) error {
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	if toolID == "" {
		toolID = fmt.Sprintf("%d", time.Now().UnixMicro())
	}
	record := db.ToolRecord{
		ToolID:        toolID,
		Timestamp:     time.Now(),
		SessionID:     sessionID,
		ToolName:      toolName,
		ToolReasoning: &toolReasoning,
		ToolData:      &toolData,
	}
	return gdb.WithContext(ctx).Create(&record).Error
}

// FindToolRecords 查询工具调用记录。
func FindToolRecords(ctx context.Context, sessionID string, start, end time.Time, limit int) ([]db.ToolRecord, error) {
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	q := gdb.WithContext(ctx).Model(&db.ToolRecord{}).
		Where("session_id = ?", sessionID).
		Where("timestamp >= ?", start).
		Where("timestamp <= ?", end).
		Order("timestamp ASC")
	if limit > 0 {
		q = q.Limit(limit)
	}
	var records []db.ToolRecord
	if err := q.Find(&records).Error; err != nil {
		return nil, err
	}
	return records, nil
}

// EnsureSession 确保聊天会话记录存在，对应 Python 版 chat_manager 的会话注册。
//
// 「确保存在」必须能**并发安全**地调用：
// 先查后插在两个 goroutine 同时为同一个新会话建档时，会撞上
// session_id 的唯一索引，后到的那个拿到 UNIQUE constraint failed。
//
// 这里的做法是：先 UPDATE（已存在就更新最后活跃时间），没有命中再 INSERT，
// 而 INSERT 带 OnConflict(DoNothing) —— 并发下别人先插进去时，
// 我们的插入静默跳过，不再报错。
func EnsureSession(ctx context.Context, session *datamodel.SessionMessage) error {
	if session == nil {
		return fmt.Errorf("会话为空")
	}
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	now := time.Now()
	nickname := session.MessageInfo.UserInfo.UserNickname

	// 1) 已存在 → 更新最后活跃时间与昵称。
	res := gdb.WithContext(ctx).Model(&db.ChatSession{}).
		Where("session_id = ?", session.SessionID).
		Updates(map[string]any{
			"last_active_timestamp": now,
			"user_nickname":         nickname,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return nil
	}

	// 2) 不存在 → 创建新会话。
	var groupID *string
	var groupName *string
	if session.MessageInfo.GroupInfo != nil {
		gid := session.MessageInfo.GroupInfo.GroupID
		gname := session.MessageInfo.GroupInfo.GroupName
		groupID = &gid
		groupName = &gname
	}
	cardname := session.MessageInfo.UserInfo.UserCardname
	accountID := session.AccountID
	scope := session.Scope
	ssn := db.ChatSession{
		SessionID:           session.SessionID,
		CreatedTimestamp:    now,
		LastActiveTimestamp: &now,
		UserID:              &session.MessageInfo.UserInfo.UserID,
		UserNickname:        &nickname,
		UserCardname:        cardname,
		GroupID:             groupID,
		GroupName:           groupName,
		Platform:            session.Platform,
		AccountID:           accountID,
		Scope:               scope,
	}
	if err := gdb.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&ssn).Error; err != nil {
		return fmt.Errorf("创建会话失败: %w", err)
	}
	log.Infof("已创建聊天会话: %s", session.SessionID)
	return nil
}

// ensure gorm import is used.
var _ = gorm.ErrRecordNotFound
