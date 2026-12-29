package agent

// 本文件把宿主的 InboundMessage 转成 aperson 内部会话消息。
//
// 关键点：session_id 必须与聊天流水线重算的结果一致，
// 因此统一走 datamodel.CalculateSessionID（platform + account + scope + 目标）。

import (
	"fmt"
	"strings"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// SessionID 计算一条入站消息对应的内部会话 ID。
//
// 宿主可用它把触发器、笔记等持久化记录绑定到具体会话
// （与 agent 内部聊天流水线使用同一套 MD5 规则）。
func SessionID(msg InboundMessage) (string, error) {
	adapter := strings.ToLower(strings.TrimSpace(msg.Adapter))
	if adapter == "" {
		return "", fmt.Errorf("agent: Adapter 不能为空")
	}
	groupID := strings.TrimSpace(msg.GroupID)
	scope := agentSessionScope(msg.AgentID)
	// Merged IM identities share one private session per agent: use the
	// canonical wzai account key for private chats instead of platform+user id.
	if canonical := strings.TrimSpace(msg.CanonicalUserID); canonical != "" && groupID == "" {
		return datamodel.CalculateSessionID("canonical", canonical, "", "", scope)
	}
	return datamodel.CalculateSessionID(
		adapter,
		strings.TrimSpace(msg.UserID),
		groupID,
		strings.TrimSpace(msg.BotID),
		scope,
	)
}

// agentSessionScope namespaces session ids by control-plane agent id while
// keeping AgentID==0 byte-for-byte compatible with legacy single-agent history.
func agentSessionScope(agentID uint) string {
	if agentID == 0 {
		return ""
	}
	return fmt.Sprintf("agent:%d", agentID)
}

// toSessionMessage 构造内部会话消息。
func toSessionMessage(msg InboundMessage, adapter string) (*datamodel.SessionMessage, error) {
	now := msg.Timestamp
	if now.IsZero() {
		now = time.Now()
	}
	userID := strings.TrimSpace(msg.UserID)
	groupID := strings.TrimSpace(msg.GroupID)
	botID := strings.TrimSpace(msg.BotID)

	canonical := strings.TrimSpace(msg.CanonicalUserID)
	scope := agentSessionScope(msg.AgentID)
	var sessionID string
	var err error
	if canonical != "" && groupID == "" {
		sessionID, err = datamodel.CalculateSessionID("canonical", canonical, "", "", scope)
	} else {
		sessionID, err = datamodel.CalculateSessionID(adapter, userID, groupID, botID, scope)
	}
	if err != nil {
		return nil, fmt.Errorf("agent: 计算 session_id 失败: %w", err)
	}

	message := &datamodel.SessionMessage{
		MessageID:       strings.TrimSpace(msg.MessageID),
		Timestamp:       now,
		ReceivedAt:      &now,
		AgentID:         msg.AgentID,
		Platform:        adapter,
		SessionID:       sessionID,
		CanonicalUserID: canonical,
	}
	if ov := msg.ModelOverride; ov != nil && (ov.Provider != "" || ov.BaseURL != "" || ov.Model != "" || ov.APIKey != "") {
		message.ModelOverride = &datamodel.ModelOverride{
			Provider: strings.TrimSpace(ov.Provider),
			BaseURL:  strings.TrimSpace(ov.BaseURL),
			Model:    strings.TrimSpace(ov.Model),
			APIKey:   strings.TrimSpace(ov.APIKey),
		}
	}
	message.GroupPersonality = strings.TrimSpace(msg.GroupPersonality)
	message.GroupReplyStyle = strings.TrimSpace(msg.GroupReplyStyle)
	if msg.GroupMemoryEnabled != nil {
		v := *msg.GroupMemoryEnabled
		message.GroupMemoryEnabled = &v
	}
	if message.MessageID == "" {
		message.MessageID = fmt.Sprintf("%s_%d", adapter, now.UnixNano())
	}
	if botID != "" {
		account := botID
		message.AccountID = &account
	}

	user := datamodel.UserInfo{UserID: userID, UserNickname: msg.UserName}
	if strings.TrimSpace(msg.CardName) != "" {
		card := msg.CardName
		user.UserCardname = &card
	}
	message.MessageInfo.UserInfo = user
	if groupID != "" {
		message.MessageInfo.GroupInfo = &datamodel.GroupInfo{
			GroupID:   groupID,
			GroupName: msg.GroupName,
		}
	}

	// 内容段：@ → 引用 → 文本 → 图片。
	sequence := datamodel.NewMessageSequence()
	for _, at := range msg.At {
		at = strings.TrimSpace(at)
		if at == "" {
			continue
		}
		sequence.Add(&datamodel.AtComponent{TargetUserID: at})
	}
	if replyTo := strings.TrimSpace(msg.ReplyTo); replyTo != "" {
		sequence.Add(&datamodel.ReplyComponent{TargetMessageID: replyTo})
		message.ReplyTo = &replyTo
	}
	text := strings.TrimSpace(msg.Text)
	if text != "" {
		sequence.Add(&datamodel.TextComponent{Text: text})
	}
	for _, img := range msg.Images {
		if len(img.Data) == 0 {
			continue
		}
		sequence.Add(&datamodel.ImageComponent{
			ByteComponent: datamodel.ByteComponent{BinaryData: img.Data},
		})
	}
	message.RawMessage = sequence

	plain := text
	message.ProcessedPlainText = &plain
	message.IsPicture = len(msg.Images) > 0
	message.IsAt = len(msg.At) > 0
	message.IsMentioned = msg.Mentioned || mentioned(msg.At, botID)
	return message, nil
}

// mentioned 判断 @ 列表是否包含机器人。
func mentioned(at []string, botID string) bool {
	if botID == "" {
		return false
	}
	for _, id := range at {
		if strings.TrimSpace(id) == botID {
			return true
		}
	}
	return false
}
