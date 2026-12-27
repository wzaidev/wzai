package webui

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/db"
)

// chatSessionView 是会话列表项。
type chatSessionView struct {
	SessionID    string     `json:"session_id"`
	Name         string     `json:"name"`
	ChatType     string     `json:"chat_type"`
	Platform     string     `json:"platform"`
	GroupID      *string    `json:"group_id,omitempty"`
	GroupName    *string    `json:"group_name,omitempty"`
	UserID       *string    `json:"user_id,omitempty"`
	UserNickname *string    `json:"user_nickname,omitempty"`
	LastActive   *time.Time `json:"last_active_timestamp,omitempty"`
	CreatedAt    time.Time  `json:"created_timestamp"`
}

// chatMessageView 是消息列表项（字段与 dashboard 前端对齐）。
type chatMessageView struct {
	ID           uint      `json:"id"`
	MessageID    string    `json:"message_id"`
	Timestamp    time.Time `json:"timestamp"`
	Platform     string    `json:"platform"`
	SessionID    string    `json:"session_id"`
	UserID       string    `json:"user_id"`
	UserNickname string    `json:"user_nickname"`
	UserCardname *string   `json:"user_cardname,omitempty"`
	GroupID      *string   `json:"group_id,omitempty"`
	GroupName    *string   `json:"group_name,omitempty"`
	IsMentioned  bool      `json:"is_mentioned"`
	IsAt         bool      `json:"is_at"`
	IsEmoji      bool      `json:"is_emoji"`
	IsPicture    bool      `json:"is_picture"`
	IsCommand    bool      `json:"is_command"`
	IsNotify     bool      `json:"is_notify"`
	ReplyTo      *string   `json:"reply_to,omitempty"`
	Text         string    `json:"text"`
	Segments     []any     `json:"segments,omitempty"`
}

// registerChatRoutes 注册聊天相关路由。
func registerChatRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/chat/sessions", a.handleChatSessions)
	g.GET("/chat/session/:id", a.handleChatSessionDetail)
	g.GET("/chat/messages", a.handleChatMessages)
	g.POST("/chat/session/:id/send", a.handleChatSend)
}

// handleChatSessions 返回聊天会话列表（显示真实群名 / 私聊对象昵称）。
func (a *api) handleChatSessions(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	limit := queryInt(c, "limit", 200, 1, 1000)
	q := gdb.Model(&db.ChatSession{})
	if search := strings.TrimSpace(c.Query("q")); search != "" {
		like := "%" + search + "%"
		q = q.Where("session_id LIKE ? OR group_name LIKE ? OR user_nickname LIKE ? OR user_cardname LIKE ?",
			like, like, like, like)
	}
	var rows []db.ChatSession
	if err := q.Order("COALESCE(last_active_timestamp, created_timestamp) DESC").Limit(limit).Find(&rows).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "查询会话失败: "+err.Error())
		return
	}
	views := make([]chatSessionView, 0, len(rows))
	for _, row := range rows {
		views = append(views, toChatSessionView(row))
	}
	c.JSON(http.StatusOK, gin.H{"sessions": views, "total": len(views)})
}

// toChatSessionView 把数据库会话转换为前端视图，并计算可读名称。
func toChatSessionView(row db.ChatSession) chatSessionView {
	name := ""
	chatType := "private"
	if row.GroupID != nil && strings.TrimSpace(*row.GroupID) != "" {
		chatType = "group"
		if row.GroupName != nil && strings.TrimSpace(*row.GroupName) != "" {
			name = *row.GroupName
		} else {
			name = "群聊 " + *row.GroupID
		}
	} else {
		if row.UserNickname != nil && strings.TrimSpace(*row.UserNickname) != "" {
			name = *row.UserNickname + " 的私聊"
		} else if row.UserID != nil && *row.UserID != "" {
			name = *row.UserID + " 的私聊"
		}
	}
	if name == "" {
		name = row.SessionID
	}
	return chatSessionView{
		SessionID:    row.SessionID,
		Name:         name,
		ChatType:     chatType,
		Platform:     row.Platform,
		GroupID:      row.GroupID,
		GroupName:    row.GroupName,
		UserID:       row.UserID,
		UserNickname: row.UserNickname,
		LastActive:   row.LastActiveTimestamp,
		CreatedAt:    row.CreatedTimestamp,
	}
}

// handleChatSessionDetail 返回单个会话详情。
func (a *api) handleChatSessionDetail(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	var row db.ChatSession
	if err := gdb.Where("session_id = ?", c.Param("id")).First(&row).Error; err != nil {
		jsonError(c, http.StatusNotFound, "not_found", "会话不存在")
		return
	}
	var count int64
	if err := gdb.Model(&db.Message{}).Where("session_id = ?", row.SessionID).Count(&count).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计消息失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"session": toChatSessionView(row), "message_count": count})
}

// handleChatMessages 分页返回指定会话的消息（按 timestamp 升序）。
func (a *api) handleChatMessages(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	sessionID := strings.TrimSpace(c.Query("session_id"))
	if sessionID == "" {
		jsonError(c, http.StatusBadRequest, "bad_request", "缺少 session_id 参数")
		return
	}
	page, size, offset := pageParams(c, 50)

	q := gdb.Model(&db.Message{}).Where("session_id = ?", sessionID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计消息失败: "+err.Error())
		return
	}
	var rows []db.Message
	if err := q.Order("timestamp ASC, id ASC").Offset(offset).Limit(size).Find(&rows).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "查询消息失败: "+err.Error())
		return
	}
	views := make([]chatMessageView, 0, len(rows))
	for _, row := range rows {
		views = append(views, toChatMessageView(row))
	}
	c.JSON(http.StatusOK, gin.H{
		"session_id": sessionID,
		"messages":   views,
		"total":      total,
		"page":       page,
		"page_size":  size,
	})
}

// toChatMessageView 转换消息模型。
func toChatMessageView(row db.Message) chatMessageView {
	text := ""
	if row.ProcessedPlainText != nil {
		text = *row.ProcessedPlainText
	}
	view := chatMessageView{
		ID:           row.ID,
		MessageID:    row.MessageID,
		Timestamp:    row.Timestamp,
		Platform:     row.Platform,
		SessionID:    row.SessionID,
		UserID:       row.UserID,
		UserNickname: row.UserNickname,
		UserCardname: row.UserCardname,
		GroupID:      row.GroupID,
		GroupName:    row.GroupName,
		IsMentioned:  row.IsMentioned,
		IsAt:         row.IsAt,
		IsEmoji:      row.IsEmoji,
		IsPicture:    row.IsPicture,
		IsCommand:    row.IsCommand,
		IsNotify:     row.IsNotify,
		ReplyTo:      row.ReplyTo,
		Text:         text,
	}
	if text != "" {
		view.Segments = []any{gin.H{"type": "text", "data": text}}
	}
	if row.IsEmoji {
		view.Segments = append(view.Segments, gin.H{"type": "emoji", "data": ""})
	}
	if row.IsPicture {
		view.Segments = append(view.Segments, gin.H{"type": "image", "data": ""})
	}
	return view
}

// handleChatSend 把 WebUI 输入注入聊天链路。
func (a *api) handleChatSend(c *gin.Context) {
	if a.deps.Chat == nil {
		notImplemented503(c, "聊天发送通道")
		return
	}
	sessionID := strings.TrimSpace(c.Param("id"))
	if sessionID == "" {
		jsonError(c, http.StatusBadRequest, "bad_request", "缺少会话 ID")
		return
	}
	var req struct {
		Text    string `json:"text"`
		Content string `json:"content"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须是 JSON")
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		text = strings.TrimSpace(req.Content)
	}
	if text == "" {
		jsonError(c, http.StatusBadRequest, "bad_request", "消息内容不能为空")
		return
	}
	msgID, err := a.deps.Chat.SendText(c.Request.Context(), sessionID, text)
	if err != nil {
		jsonError(c, http.StatusBadGateway, "send_failed", "发送失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "session_id": sessionID, "message_id": msgID})
}
