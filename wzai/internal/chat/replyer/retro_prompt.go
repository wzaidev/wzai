package replyer

// retro_prompt.go 对应 Python src/chat/replyer/retro_prompt.py。
//
// Python 版 RetroReplyPromptMixin 在复古模式下把人设与注意事项放在首条 system 消息，
// 其余模板作为一条 user 消息发送。Go 版只保留模式判断与消息合并的纯逻辑；
// 具体的提示词模板渲染由 prompt 包负责。
//
// 这里的函数命名与 Python 保持对应，便于上层 services/maisaka 层组装。

// UsesRetroPrompt 判断是否启用复古提示词模式。
//
// 对应 Python：BaseMaisakaReplyGenerator._uses_retro_prompt。
func UsesRetroPrompt(enableRetro bool) bool { return enableRetro }

// BuildReplyReferenceMessage 有 reply reference 时只使用参考，否则使用 Planner 正文。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_reply_reference_message。
func BuildReplyReferenceMessage(replyReason, replyReference string) string {
	normalizedReference := trimSpace(replyReference)
	if normalizedReference != "" {
		return normalizedReference
	}
	return trimSpace(replyReason)
}

// BuildFinalUserMessage 构造 replyer 的最终用户消息。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_final_user_message 的纯文本拼接部分。
// sections 按顺序以空行分隔拼接。
func BuildFinalUserMessage(sections []string) string {
	filtered := make([]string, 0, len(sections))
	for _, section := range sections {
		if trimSpace(section) != "" {
			filtered = append(filtered, section)
		}
	}
	return joinNonEmpty(filtered, "\n\n")
}

func trimSpace(s string) string {
	// strings.TrimSpace 的本地实现，避免为单个函数引入额外 import。
	if s == "" {
		return s
	}
	start := 0
	for start < len(s) && isSpaceByte(s[start]) {
		start++
	}
	end := len(s)
	for end > start && isSpaceByte(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func joinNonEmpty(parts []string, sep string) string {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0]
	}
	total := 0
	for _, part := range parts {
		total += len(part)
	}
	total += len(sep) * (len(parts) - 1)
	buf := make([]byte, 0, total)
	for i, part := range parts {
		if i > 0 {
			buf = append(buf, sep...)
		}
		buf = append(buf, part...)
	}
	return string(buf)
}
