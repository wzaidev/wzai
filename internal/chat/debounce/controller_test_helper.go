package debounce

import (
	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// buildTestMessage 构造测试用的 SessionMessage。
func buildTestMessage(componentTypes []string, text string) *datamodel.SessionMessage {
	seq := datamodel.NewMessageSequence()
	for _, typ := range componentTypes {
		switch typ {
		case "text":
			seq.Add(&datamodel.TextComponent{Text: text})
		case "image":
			seq.Add(&datamodel.ImageComponent{})
		case "emoji":
			seq.Add(&datamodel.EmojiComponent{})
		case "voice":
			seq.Add(&datamodel.VoiceComponent{})
		case "file":
			seq.Add(&datamodel.FileComponent{})
		case "reply":
			seq.Add(&datamodel.ReplyComponent{TargetMessageID: "r1"})
		}
	}
	return &datamodel.SessionMessage{RawMessage: seq}
}
