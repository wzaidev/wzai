package replyer

import (
	"strings"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
)

// ReplyerManager 统一管理不同类型的回复生成器。
//
// 对应 Python：replyer_manager.ReplyerManager。
// Go 版只保留实例缓存与按会话获取生成器的抽象；
// 具体生成器（MaisakaReplyGenerator）由 services/maisaka 层实现并注入。
type ReplyerManager struct {
	repliers map[string]ReplyGenerator
	factory  ReplyerFactory
}

// ReplyGenerator 是回复生成器接口。
//
// 对应 Python：MaisakaReplyGenerator（由 BaseMaisakaReplyGenerator 提供实现）。
type ReplyGenerator interface {
	// GenerateReply 生成回复文本。
	GenerateReply(ctx ReplyRequest) (ReplyResult, error)
}

// ReplyerFactory 按会话创建回复生成器。
type ReplyerFactory func(sessionID string, requestType string) (ReplyGenerator, error)

// NewReplyerManager 创建回复管理器。
func NewReplyerManager(factory ReplyerFactory) *ReplyerManager {
	return &ReplyerManager{repliers: make(map[string]ReplyGenerator), factory: factory}
}

// GetReplyer 按会话和 replyer 类型获取实例。
//
// 对应 Python：ReplyerManager.get_replyer。
func (m *ReplyerManager) GetReplyer(sessionID, requestType string) (ReplyGenerator, error) {
	if sessionID == "" {
		return nil, nil
	}
	cacheKey := requestType + ":" + sessionID
	if replyer, ok := m.repliers[cacheKey]; ok {
		return replyer, nil
	}
	if m.factory == nil {
		return nil, nil
	}
	replyer, err := m.factory(sessionID, requestType)
	if err != nil {
		return nil, err
	}
	m.repliers[cacheKey] = replyer
	return replyer, nil
}

// ReplyRequest 是生成回复所需的输入。
type ReplyRequest struct {
	StreamID              string
	ReplyReason           string
	ReplyMessage          *datamodel.SessionMessage
	ChatHistory           []datamodel.SessionMessage
	ExpressionHabits      string
	SelectedExpressionIDs []int
	ReplyToolArgs         map[string]any
	EnableSplitter        bool
	EnableChineseTypo     bool
}

// ReplyResult 是生成回复的输出。
type ReplyResult struct {
	Success                   bool
	Text                      string
	SelectedExpressionIDs     []int
	SelectedExpressionDetails []map[string]any
	ErrorMessage              string
}

// ResolveEnableVisualMessage 根据本次实际选中的回复模型决定是否发送图片。
//
// 对应 Python：BaseMaisakaReplyGenerator._resolve_enable_visual_message。
func ResolveEnableVisualMessage(modelVisual bool) bool { return modelVisual }

// SelectReplyStyle 返回 replyer 使用的基础表达风格。
//
// 对应 Python：BaseMaisakaReplyGenerator._select_reply_style。
func SelectReplyStyle(cfg *config.PersonalityConfig) string {
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(cfg.ReplyStyle)
}

// BuildGroupChatAttentionBlock 构建当前聊天场景下的额外注意事项块。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_group_chat_attention_block。
func BuildGroupChatAttentionBlock(sessionID string, isGroup bool, cfg *config.Config) string {
	if sessionID == "" || cfg == nil {
		return ""
	}
	promptLines := make([]string, 0, 2)
	if isGroup {
		if groupChatPrompt := strings.TrimSpace(cfg.Chat.ReplyStyle.GroupChatPrompt); groupChatPrompt != "" {
			promptLines = append(promptLines, "通用注意事项：\n"+groupChatPrompt)
		}
	} else {
		if privateChatPrompt := strings.TrimSpace(cfg.Chat.ReplyStyle.PrivateChatPrompts); privateChatPrompt != "" {
			promptLines = append(promptLines, "通用注意事项：\n"+privateChatPrompt)
		}
	}
	if len(promptLines) == 0 {
		return ""
	}
	return "在该聊天中的注意事项：\n" + strings.Join(promptLines, "\n\n") + "\n"
}

// CoerceHookBool 把 hook 返回值转换为布尔。
//
// 对应 Python：BaseMaisakaReplyGenerator._coerce_hook_bool。
func CoerceHookBool(value any, defaultValue bool) bool {
	if value == nil {
		return defaultValue
	}
	if b, ok := value.(bool); ok {
		return b
	}
	normalized := strings.ToLower(strings.TrimSpace(toString(value)))
	switch normalized {
	case "1", "true", "yes", "on", "retry":
		return true
	case "0", "false", "no", "off", "continue":
		return false
	default:
		return defaultValue
	}
}

func toString(v any) string {
	if v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	default:
		return ""
	}
}
