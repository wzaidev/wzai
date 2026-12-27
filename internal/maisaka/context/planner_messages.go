package context

// 本文件移植 src/maisaka/context/planner_messages.py。
//
// 构造 Maisaka 规划器使用的统一消息前缀（XML 属性形式）。

import (
	"fmt"
	"html"
	"strings"
	"time"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

// PlannerPrefixOptions 是构造规划器前缀的参数。
type PlannerPrefixOptions struct {
	Timestamp        time.Time
	UserName         string
	GroupCard        string
	MessageID        string
	ChatID           string
	QuoteIDs         []string
	IncludeMessageID bool
	IncludeChatID    bool
	IsSelfMessage    bool
	ChatName         string // 由调用方解析，避免依赖 chat_manager
}

// BuildPlannerPrefix 构造 Maisaka 规划器使用的统一消息前缀。
//
// 对应 Python 的 build_planner_prefix。返回形如：
// <message msg_id="..." time="..." user="...">\n
func BuildPlannerPrefix(opts PlannerPrefixOptions) string {
	attrs := make([]string, 0, 8)
	if opts.IncludeMessageID {
		attrs = append(attrs, fmt.Sprintf(`msg_id="%s"`, html.EscapeString(ToDisplayMessageID(opts.MessageID))))
	}
	if opts.IncludeChatID {
		normalizedChatID := strings.TrimSpace(opts.ChatID)
		if normalizedChatID != "" {
			attrs = append(attrs, fmt.Sprintf(`session_id="%s"`, html.EscapeString(normalizedChatID)))
			if opts.ChatName != "" {
				attrs = append(attrs, fmt.Sprintf(`chat_name="%s"`, html.EscapeString(opts.ChatName)))
			}
		}
	}
	if quote := formatQuoteIDs(opts.QuoteIDs); quote != "" {
		attrs = append(attrs, fmt.Sprintf(`quote="%s"`, html.EscapeString(quote)))
	}
	attrs = append(attrs,
		fmt.Sprintf(`time="%s"`, html.EscapeString(opts.Timestamp.Format("15:04:05"))),
		fmt.Sprintf(`user="%s"`, html.EscapeString(opts.UserName)),
	)
	if groupCard := strings.TrimSpace(opts.GroupCard); groupCard != "" {
		attrs = append(attrs, fmt.Sprintf(`group_card="%s"`, html.EscapeString(groupCard)))
	}
	if opts.IsSelfMessage {
		attrs = append(attrs, `is_self_message="true"`)
	}
	return "<message " + strings.Join(attrs, " ") + ">\n"
}

// formatQuoteIDs 将引用消息 ID 列表格式化为 XML 属性值。
func formatQuoteIDs(quoteIDs []string) string {
	normalized := make([]string, 0, len(quoteIDs))
	seen := make(map[string]struct{}, len(quoteIDs))
	for _, raw := range quoteIDs {
		quoteID := ToDisplayMessageID(raw)
		if quoteID == "" {
			continue
		}
		if _, exists := seen[quoteID]; exists {
			continue
		}
		seen[quoteID] = struct{}{}
		normalized = append(normalized, quoteID)
	}
	return strings.Join(normalized, ",")
}

// ExtractQuoteIDsFromMessageSequence 从消息片段中提取引用目标 ID。
func ExtractQuoteIDsFromMessageSequence(seq *MessageSequence) []string {
	if seq == nil {
		return nil
	}
	quoteIDs := make([]string, 0)
	seen := make(map[string]struct{})
	for _, component := range seq.Components {
		reply, ok := component.(*message.ReplyComponent)
		if !ok {
			continue
		}
		quoteID := strings.TrimSpace(reply.TargetMessageID)
		if quoteID == "" {
			continue
		}
		if _, exists := seen[quoteID]; exists {
			continue
		}
		seen[quoteID] = struct{}{}
		quoteIDs = append(quoteIDs, quoteID)
	}
	return quoteIDs
}

// BuildPlannerPrefixFromSessionMessage 根据真实会话消息构造规划器前缀。
func BuildPlannerPrefixFromSessionMessage(msg *message.SessionMessage, includeMessageID, includeChatID, isSelfMessage bool) string {
	userInfo := msg.MessageInfo.UserInfo
	userName := userInfo.UserNickname
	if userName == "" {
		userName = userInfo.UserID
	}
	groupCard := ""
	if userInfo.UserCardname != nil {
		groupCard = *userInfo.UserCardname
	}
	return BuildPlannerPrefix(PlannerPrefixOptions{
		Timestamp:        msg.Timestamp,
		UserName:         userName,
		GroupCard:        groupCard,
		MessageID:        msg.MessageID,
		ChatID:           msg.SessionID,
		QuoteIDs:         ExtractQuoteIDsFromMessageSequence(messageSequenceFromRaw(msg)),
		IncludeMessageID: includeMessageID && !msg.IsNotify && msg.MessageID != "",
		IncludeChatID:    includeChatID,
		IsSelfMessage:    isSelfMessage,
	})
}

func messageSequenceFromRaw(msg *message.SessionMessage) *MessageSequence {
	if msg.RawMessage == nil {
		return nil
	}
	return &MessageSequence{Components: msg.RawMessage.Components}
}
