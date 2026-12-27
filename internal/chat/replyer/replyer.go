// Package replyer 移植 Python 版 src/chat/replyer/*。
//
// 聚焦在可独立测试的纯逻辑：表达选择结果、句子风格切换、
// 回复段合并与输出指令。Maisaka 完整生成器依赖 maisaka 运行时与
// 插件运行时，由 services/maisaka 层负责装配，本包只提供可复用部件。
package replyer

import (
	"strings"

	"github.com/maibot/maibot/internal/config"
)

// ReplyContext 是 Maisaka replyer 使用的回复上下文。
//
// 对应 Python：maisaka_generator_base.MaisakaReplyContext。
type ReplyContext struct {
	ExpressionHabits      string
	SelectedExpressionIDs []int
	SelectedExpressions   []map[string]any
}

// SelectionResult 是表达方式选择结果。
//
// 对应 Python：maisaka_expression_selector.MaisakaExpressionSelectionResult。
type SelectionResult struct {
	ExpressionHabits      string
	SelectedExpressionIDs []int
	SelectedExpressions   []map[string]any
}

// MaxSelectedExpressions 与 Python MAX_SELECTED_EXPRESSIONS 一致。
const MaxSelectedExpressions = 5

// BuildExpressionHabitsBlock 构建表达习惯提示块。
//
// 对应 Python：MaisakaExpressionSelector._build_expression_habits_block。
func BuildExpressionHabitsBlock(selected []map[string]any) string {
	if len(selected) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("你可以视情况自由使用以下句式：\n")
	for _, expression := range selected {
		situation := strOrEmpty(expression["situation"])
		style := strOrEmpty(expression["style"])
		b.WriteString("- 当\"" + situation + "\"时，可以用\"" + style + "\"来表达。\n")
	}
	return b.String()
}

// FormatExpressionIntent 格式化 planner 传入的表达选择意图。
//
// 对应 Python：MaisakaExpressionSelector._format_expression_intent。
func FormatExpressionIntent(replyToolArgs map[string]any) string {
	if replyToolArgs == nil {
		return ""
	}
	rawIntent, ok := replyToolArgs["expression_intent"]
	if !ok || rawIntent == nil {
		return ""
	}

	fieldLabels := []struct {
		field string
		label string
	}{
		{"focus", "贴合对象"},
		{"reply_act", "回复动作"},
		{"scene", "表达场景"},
		{"tone", "期望语气"},
		{"prefer", "优先表达"},
		{"avoid", "避免表达"},
	}

	var b strings.Builder
	if intent, ok := rawIntent.(map[string]any); ok {
		anyLine := false
		for _, fl := range fieldLabels {
			value, exists := intent[fl.field]
			if !exists || value == nil {
				continue
			}
			normalized := ""
			switch v := value.(type) {
			case []any:
				parts := make([]string, 0, len(v))
				for _, item := range v {
					if s := strings.TrimSpace(strOrEmpty(item)); s != "" {
						parts = append(parts, s)
					}
				}
				normalized = strings.Join(parts, "、")
			default:
				normalized = strings.TrimSpace(strOrEmpty(v))
			}
			if normalized == "" {
				continue
			}
			b.WriteString("- " + fl.label + "：" + normalized + "\n")
			anyLine = true
		}
		if !anyLine {
			return ""
		}
		return "表达选择意图：\n" + strings.TrimRight(b.String(), "\n")
	}

	normalized := strings.TrimSpace(strOrEmpty(rawIntent))
	if normalized == "" {
		return ""
	}
	return "表达选择意图：\n- 表达意图：" + normalized
}

// BuildExpressionQueryText 构建表达检索与精排共用的匹配依据文本。
//
// 对应 Python：MaisakaExpressionSelector._build_expression_query_text。
func BuildExpressionQueryText(replyReason string, replyToolArgs map[string]any) string {
	var b strings.Builder
	if intent := FormatExpressionIntent(replyToolArgs); intent != "" {
		b.WriteString(intent)
		b.WriteString("\n\n")
	}

	if replyToolArgs != nil {
		if reference, ok := replyToolArgs["reply_reference"].(string); ok {
			reference = strings.TrimSpace(reference)
			if reference != "" {
				b.WriteString("回复信息参考：\n")
				b.WriteString(reference)
				return b.String()
			}
		}
	}

	normalized := strings.TrimSpace(replyReason)
	if normalized != "" {
		b.WriteString("Planner 推理：\n")
		b.WriteString(normalized)
	}
	return b.String()
}

// FormatCandidatePreview 构建候选表达方式的简短日志预览。
//
// 对应 Python：MaisakaExpressionSelector._format_candidate_preview。
func FormatCandidatePreview(candidates []map[string]any) string {
	if len(candidates) == 0 {
		return ""
	}
	limit := len(candidates)
	if limit > 5 {
		limit = 5
	}
	parts := make([]string, 0, limit)
	for _, candidate := range candidates[:limit] {
		id := formatID(candidate["id"])
		situation := strings.TrimSpace(strOrEmpty(candidate["situation"]))
		style := strings.TrimSpace(strOrEmpty(candidate["style"]))
		count := formatCount(candidate["count"])
		parts = append(parts, "id="+id+", situation=\""+situation+"\", style=\""+style+"\", count="+count)
	}
	return strings.Join(parts, "; ")
}

// BuildRequestedReplyStyleMessage 根据 reply 工具参数构建本次回复的篇幅要求。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_requested_reply_style_message。
func BuildRequestedReplyStyleMessage(replyStyle string) string {
	styleMessages := map[string]string{
		"简短表达": "请简短的回复，允许句子残缺，奇怪表达，倒装，省略，符合口语习惯，符合省力随意回复习惯",
		"正常回复": "",
		"长回复":  "可以针对问题做出较为详细的评论和说明",
	}
	normalized := strings.TrimSpace(replyStyle)
	if normalized == "" {
		return ""
	}
	if msg, ok := styleMessages[normalized]; ok {
		return msg
	}
	return styleMessages["正常回复"]
}

// BuildTemporaryReplyStyleMessage 构建一次性备用表达风格消息。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_temporary_reply_style_message。
func BuildTemporaryReplyStyleMessage(replyStyle string) string {
	normalized := strings.TrimSpace(replyStyle)
	if normalized == "" {
		return ""
	}
	return "你的说话风格可以尝试：\n" + normalized
}

// BuildReplyerOutputInstruction 构建 replyer 的最终输出格式说明。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_replyer_output_instruction。
func BuildReplyerOutputInstruction(locale string) string {
	locale = strings.ToLower(strings.TrimSpace(locale))
	if strings.HasPrefix(locale, "en") {
		return "Please do not output any extra content (including unnecessary prefixes or suffixes, " +
			"colons, brackets, stickers, plain at, or @). Only output the message content itself."
	}
	if strings.HasPrefix(locale, "ja") {
		return "余計な内容（不要な前置きや後置き、コロン、括弧、スタンプ、通常の at や @ など）は出力せず、" +
			"発言内容だけを出力してください。"
	}
	return "请注意不要输出多余内容(包括不必要的前后缀，冒号，括号，表情包，@等 )，只输出发言内容就好。"
}

// BuildPersonalityPrompt 构建 replyer 使用的人设提示。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_personality_prompt。
func BuildPersonalityPrompt(cfg *config.Config) string {
	if cfg == nil {
		return "你的名字是麦麦。\n是人类。"
	}
	botName := strings.TrimSpace(cfg.Bot.Nickname)
	if botName == "" {
		botName = "麦麦"
	}
	aliasNames := cfg.Bot.AliasNames
	botAliases := ""
	if len(aliasNames) > 0 {
		botAliases = "，也有人叫你" + strings.Join(aliasNames, ",")
	}
	personality := strings.TrimSpace(cfg.Personality.Personality)
	if personality == "" {
		personality = "是人类。"
	}
	return "你的名字是" + botName + botAliases + "。\n" + personality
}

// SelectTemporaryReplyStyle 按配置概率选择本次回复的一次性备用表达风格。
//
// 对应 Python：BaseMaisakaReplyGenerator._select_temporary_reply_style。
// randFloat 为 nil 时使用全局随机源。
func SelectTemporaryReplyStyle(cfg *config.PersonalityConfig, randFloat func() float64) string {
	if cfg == nil {
		return ""
	}
	candidateStyles := make([]string, 0, len(cfg.MultipleReplyStyle))
	for _, style := range cfg.MultipleReplyStyle {
		if trimmed := strings.TrimSpace(style); trimmed != "" {
			candidateStyles = append(candidateStyles, trimmed)
		}
	}
	if len(candidateStyles) == 0 {
		return ""
	}
	probability := cfg.MultipleProbability
	if probability <= 0 {
		return ""
	}
	r := randFloat
	if r == nil {
		r = defaultRandFloat
	}
	if r() > probability {
		return ""
	}
	idx := int(r() * float64(len(candidateStyles)))
	if idx < 0 || idx >= len(candidateStyles) {
		idx = 0
	}
	return candidateStyles[idx]
}

// NormalizeReplyToolArgs 规范化 reply 工具透传给 replyer 的额外参数。
//
// 对应 Python：BaseMaisakaReplyGenerator._normalize_reply_tool_args。
func NormalizeReplyToolArgs(rawValue any) map[string]any {
	if rawMap, ok := rawValue.(map[string]any); ok {
		return rawMap
	}
	return map[string]any{}
}

// NormalizeAttachmentItems 将 reply 附件参数统一为列表。
//
// 对应 Python：BaseMaisakaReplyGenerator._normalize_attachment_items。
func NormalizeAttachmentItems(rawValue any) []any {
	if rawValue == nil || rawValue == "" {
		return nil
	}
	switch v := rawValue.(type) {
	case []any:
		return v
	case string, map[string]any:
		return []any{v}
	default:
		return nil
	}
}

// JoinChineseItems 用中文连接词拼接字符串列表。
//
// 对应 Python：BaseMaisakaReplyGenerator._join_chinese_items。
func JoinChineseItems(items []string) string {
	normalized := make([]string, 0, len(items))
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			normalized = append(normalized, trimmed)
		}
	}
	switch len(normalized) {
	case 0:
		return ""
	case 1:
		return normalized[0]
	case 2:
		return normalized[0] + " 和 " + normalized[1]
	default:
		return strings.Join(normalized[:len(normalized)-1], "、") + " 和 " + normalized[len(normalized)-1]
	}
}

// BuildRetryConstraintSentence 构建重生成约束句子。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_retry_constraint_sentence。
func BuildRetryConstraintSentence(retryReason, rejectedResponse string) string {
	normalizedReason := strings.TrimSpace(strings.Join(strings.Fields(retryReason), " "))
	normalizedReason = strings.TrimRight(normalizedReason, "。！？!?；;，,")
	if normalizedReason == "" {
		return ""
	}
	normalizedResponse := strings.Join(strings.Fields(rejectedResponse), " ")
	normalizedResponse = strings.ReplaceAll(normalizedResponse, `"`, `\"`)
	return "由于" + normalizedReason + "，之前生成的回复\"" + normalizedResponse + "\"不符合要求，你需要重新生成回复。"
}

// BuildReplyRequirements 构建 replyer 本轮额外回复要求。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_reply_requirements。
func BuildReplyRequirements(extraPrompt string, retryConstraints []string, maxRetries int) string {
	var blocks []string
	normalizedExtra := strings.TrimSpace(extraPrompt)
	if normalizedExtra != "" {
		blocks = append(blocks, "【额外回复要求】\n"+normalizedExtra)
	}
	if len(retryConstraints) > 0 {
		lines := []string{"【重生成约束】"}
		start := len(retryConstraints) - maxRetries
		if start < 0 {
			start = 0
		}
		lines = append(lines, retryConstraints[start:]...)
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	return strings.Join(blocks, "\n\n")
}

// ReplyerMaxHookRetries 与 Python REPLYER_MAX_HOOK_RETRIES 一致。
const ReplyerMaxHookRetries = 3

// DuplicateTargetReplyReminderArg 对应 Python DUPLICATE_TARGET_REPLY_REMINDER_ARG。
const DuplicateTargetReplyReminderArg = "_duplicate_target_reply_reminder"

// IsPromptExampleExpressionStyle 判断是否为提示词示例中的表达风格（不应进入候选）。
//
// Python 版在 learners.expression_style_utils 中实现；
// Go 版用等价的占位检测，避免本包依赖 learn 包。
func IsPromptExampleExpressionStyle(style string) bool {
	normalized := strings.TrimSpace(style)
	return normalized == "" || strings.HasPrefix(normalized, "[示例") || strings.HasPrefix(normalized, "示例:")
}

// NormalizeExpressionStyle 规范化表达风格，供学习与候选使用。
//
// 对应 Python：learners.expression_style_utils.normalize_expression_style_for_learning。
func NormalizeExpressionStyle(style string) string {
	return strings.TrimSpace(style)
}

func strOrEmpty(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func formatID(v any) string {
	if v == nil {
		return ""
	}
	switch id := v.(type) {
	case int:
		return intToString(id)
	case int64:
		return intToString(int(id))
	case float64:
		return intToString(int(id))
	case string:
		return id
	default:
		return ""
	}
}

func formatCount(v any) string {
	if v == nil {
		return "1"
	}
	switch count := v.(type) {
	case int:
		return intToString(count)
	case int64:
		return intToString(int(count))
	case float64:
		return intToString(int(count))
	case string:
		return count
	default:
		return "1"
	}
}

func intToString(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// defaultRandFloat 在未注入随机源时使用 math/rand 全局实例。
func defaultRandFloat() float64 { return globalRandFloat() }
