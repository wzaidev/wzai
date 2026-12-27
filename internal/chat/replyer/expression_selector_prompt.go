package replyer

import (
	"strings"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// NormalizeHistoryLine 规范化历史消息为单行预览。
//
// 对应 Python：MaisakaExpressionSelector._normalize_history_line。
func NormalizeHistoryLine(role, plainText string) string {
	content := strings.Join(strings.Fields(plainText), " ")
	if len([]rune(content)) > 120 {
		content = string([]rune(content)[:120]) + "..."
	}
	if content == "" {
		return ""
	}
	return "- " + role + ": " + content
}

// BuildChatInfo 构建聊天历史预览。
//
// 对应 Python：MaisakaExpressionSelector._build_chat_info。
func BuildChatInfo(messages []HistoryMessage, limit int) string {
	if limit <= 0 {
		limit = 10
	}
	if len(messages) > limit {
		messages = messages[len(messages)-limit:]
	}
	lines := make([]string, 0, len(messages))
	for _, message := range messages {
		line := NormalizeHistoryLine(message.Role, message.PlainText)
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// HistoryMessage 是 _build_chat_info 使用的历史消息视图。
type HistoryMessage struct {
	Role      string
	PlainText string
}

// BuildSelectorPrompt 构建表达方式选择器的提示词。
//
// 对应 Python：MaisakaExpressionSelector._build_selector_prompt。
// 完整模板由 prompt 包渲染；这里只构建候选行。
func BuildSelectorPrompt(candidates []ExpressionCandidate) string {
	lines := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		lines = append(lines, candidate.LinePreview())
	}
	return strings.Join(lines, "\n")
}

// LinePreview 返回候选在选择器提示词中的一行预览。
func (c ExpressionCandidate) LinePreview() string {
	return intToString(c.ID) + ": 情景=" + c.Situation + " | 风格=" + c.Style
}

// SerializeReplyMessage 序列化回复目标消息为字典。
//
// 对应 Python：MaisakaExpressionSelector._serialize_reply_message。
func SerializeReplyMessage(replyMessage *datamodel.SessionMessage) map[string]any {
	if replyMessage == nil {
		return nil
	}
	text := ""
	if replyMessage.ProcessedPlainText != nil {
		text = *replyMessage.ProcessedPlainText
	}
	return map[string]any{
		"message_id": replyMessage.MessageID,
		"text":       text,
	}
}

// BuildKeywordReactionPrompt 构建关键词反应提示块。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_keyword_reaction_prompt。
func BuildKeywordReactionPrompt(matchText string, keywordRules, regexRules []KeywordRule) string {
	matchText = strings.TrimSpace(matchText)
	if matchText == "" {
		return ""
	}
	matched := make([]string, 0)
	for _, rule := range keywordRules {
		keywords := make([]string, 0, len(rule.Keywords))
		for _, keyword := range rule.Keywords {
			if trimmed := strings.TrimSpace(keyword); trimmed != "" {
				keywords = append(keywords, trimmed)
			}
		}
		if len(keywords) == 0 {
			continue
		}
		hit := false
		for _, keyword := range keywords {
			if strings.Contains(matchText, keyword) {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		reaction := strings.TrimSpace(rule.Reaction)
		if reaction != "" {
			matched = append(matched, reaction)
		}
	}
	if len(matched) == 0 {
		return ""
	}
	lines := make([]string, 0, len(matched))
	for _, reaction := range matched {
		lines = append(lines, "- "+reaction)
	}
	return "【关键词反应】\n最新消息命中了预设反应规则，请在回复时优先参考以下要求：\n" +
		strings.Join(lines, "\n") + "\n"
}

// KeywordRule 是关键词/正则触发规则。
//
// 对应 Python：config.KeywordRuleConfig。
type KeywordRule struct {
	Keywords []string
	Regex    []string
	Reaction string
}
