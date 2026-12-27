package context

// 本文件移植 src/maisaka/context/clear_context.py。

import (
	"strings"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

const (
	// ClearContextCommand 是 Maisaka 短期上下文清理指令。
	ClearContextCommand = "/clear"
	// ClearContextMarkerKey 是标记键。
	ClearContextMarkerKey = "maisaka_context_cleared"
	// ClearContextInterceptLevel 是拦截级别。
	ClearContextInterceptLevel = 1
)

// IsClearContextCommand 判断消息文本是否是完整的 `/clear` 指令。
func IsClearContextCommand(text string) bool {
	return strings.TrimSpace(text) == ClearContextCommand
}

// MarkClearContextCommand 把消息标记为 Maisaka 上下文清理边界。
func MarkClearContextCommand(msg *message.SessionMessage) {
	if msg == nil {
		return
	}
	msg.IsCommand = true
	if msg.MessageInfo.AdditionalConfig == nil {
		msg.MessageInfo.AdditionalConfig = map[string]any{}
	}
	msg.MessageInfo.AdditionalConfig[ClearContextMarkerKey] = true
	msg.MessageInfo.AdditionalConfig["intercept_message_level"] = ClearContextInterceptLevel
}

// IsClearContextMarker 判断消息是否是已经执行过的上下文清理边界。
func IsClearContextMarker(msg *message.SessionMessage) bool {
	if msg == nil {
		return false
	}
	v, ok := msg.MessageInfo.AdditionalConfig[ClearContextMarkerKey]
	if !ok {
		return false
	}
	flag, ok := v.(bool)
	return msg.IsCommand && ok && flag
}

// SelectMessagesAfterLatestClearMarker 仅保留最后一次清理之后可恢复的非指令消息。
func SelectMessagesAfterLatestClearMarker(messages []*message.SessionMessage) []*message.SessionMessage {
	startIndex := 0
	for i, msg := range messages {
		if IsClearContextMarker(msg) {
			startIndex = i + 1
		}
	}
	out := make([]*message.SessionMessage, 0, len(messages)-startIndex)
	for _, msg := range messages[startIndex:] {
		if msg.IsCommand {
			continue
		}
		out = append(out, msg)
	}
	return out
}
