package debounce

import (
	"strings"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// 消息形态常量，对应 Python get_message_shape 的 kind 取值。
const (
	ShapeText  = 0
	ShapeImage = 1
	ShapeEmoji = 2
	ShapeOther = 3
)

// GetMessageShape 从原始消息组件读取类型和文字长度，避免把识图描述当作用户文字。
//
// 对应 Python：debounce/message_adapter.py 的 get_message_shape。
// 返回 (kind, textLen)：
//   - 1 表示含图片；
//   - 2 表示含表情包（且无图片）；
//   - 3 表示含语音/合并转发/文件/视频；
//   - 0 表示纯文本。
func GetMessageShape(msg *datamodel.SessionMessage) (int, int) {
	if msg == nil || msg.RawMessage == nil {
		return ShapeText, 0
	}
	names := make(map[string]struct{}, len(msg.RawMessage.Components))
	var text strings.Builder
	for _, component := range msg.RawMessage.Components {
		if component == nil {
			continue
		}
		names[component.FormatName()] = struct{}{}
		if textComponent, ok := component.(*datamodel.TextComponent); ok {
			text.WriteString(textComponent.Text)
		}
	}

	kind := ShapeText
	if _, ok := names["image"]; ok {
		kind = ShapeImage
	} else if _, ok := names["emoji"]; ok {
		kind = ShapeEmoji
	} else {
		for _, name := range []string{"voice", "forward", "forward_node", "file", "video"} {
			if _, ok := names[name]; ok {
				kind = ShapeOther
				break
			}
		}
	}
	return kind, len([]rune(strings.TrimSpace(text.String())))
}

// IsBareImage 判断消息是否「裸图」：含图片且没有用户原文。
func IsBareImage(msg *datamodel.SessionMessage) bool {
	kind, textLen := GetMessageShape(msg)
	return kind == ShapeImage && textLen == 0
}

// IsPureEmoji 判断消息是否纯表情包：含表情包且没有用户原文。
func IsPureEmoji(msg *datamodel.SessionMessage) bool {
	kind, textLen := GetMessageShape(msg)
	return kind == ShapeEmoji && textLen == 0
}
