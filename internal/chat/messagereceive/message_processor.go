package messagereceive

import (
	"context"
	"fmt"
	"strings"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
)

// MsgIDMapping 是回复消息内容缓存。
//
// 对应 Python：message.MsgIDMapping。
type MsgIDMapping struct {
	mapping map[string]MsgIDMappingEntry
}

// MsgIDMappingEntry 缓存一条引用消息的文本与发送者信息。
type MsgIDMappingEntry struct {
	Content  string
	Sender   datamodel.UserInfo
	Resolved bool
}

// NewMsgIDMapping 创建空映射。
func NewMsgIDMapping() *MsgIDMapping {
	return &MsgIDMapping{mapping: make(map[string]MsgIDMappingEntry)}
}

// Set 写入一条缓存。
func (m *MsgIDMapping) Set(messageID string, content string, sender datamodel.UserInfo) {
	m.mapping[messageID] = MsgIDMappingEntry{Content: content, Sender: sender, Resolved: true}
}

// Get 读取一条缓存。
func (m *MsgIDMapping) Get(messageID string) (MsgIDMappingEntry, bool) {
	entry, ok := m.mapping[messageID]
	return entry, ok
}

// ProcessOptions 控制消息组件处理行为。
type ProcessOptions struct {
	// EnableHeavyMediaAnalysis 是否同步执行图片与表情包描述生成。
	EnableHeavyMediaAnalysis bool
	// EnableVoiceTranscription 是否同步执行语音转写。
	EnableVoiceTranscription bool
}

// MessageProcessor 把消息组件转成文本，是 Python SessionMessage.process 的等价实现。
//
// Python 版会异步并发处理各组件；Go 版在单一 goroutine 内顺序处理，
// 因为图片/表情描述由调用方通过依赖注入提供，并发收益有限且更难保证顺序。
type MessageProcessor struct {
	imageProvider  ImageDescriptionProvider
	emojiProvider  EmojiDescriptionProvider
	voiceProvider  VoiceTranscriptionProvider
	replyResolver  ReplyResolver
	botSelfChecker func(platform, userID string) bool
	botNickname    string
	log            *logger.Logger
}

// NewMessageProcessor 创建处理器。
func NewMessageProcessor(
	imageProvider ImageDescriptionProvider,
	emojiProvider EmojiDescriptionProvider,
	voiceProvider VoiceTranscriptionProvider,
	replyResolver ReplyResolver,
	botSelfChecker func(platform, userID string) bool,
	botNickname string,
) *MessageProcessor {
	return &MessageProcessor{
		imageProvider:  imageProvider,
		emojiProvider:  emojiProvider,
		voiceProvider:  voiceProvider,
		replyResolver:  replyResolver,
		botSelfChecker: botSelfChecker,
		botNickname:    botNickname,
		log:            logger.Get("chat_message"),
	}
}

// Process 处理消息内容并转化为纯文本。
//
// 对应 Python：SessionMessage.process。
func (p *MessageProcessor) Process(ctx context.Context, msg *datamodel.SessionMessage, opts ProcessOptions) error {
	if msg == nil || msg.RawMessage == nil {
		return fmt.Errorf("消息或其原始组件为空")
	}
	p.removeVoicePlaceholderTextComponents(msg)

	idContentMap := NewMsgIDMapping()
	processed := make([]string, 0, len(msg.RawMessage.Components))
	for _, component := range msg.RawMessage.Components {
		if component == nil {
			continue
		}
		text, err := p.processSingleComponent(ctx, component, idContentMap, 0, opts)
		if err != nil {
			p.log.Errorf("处理消息组件时发生错误: %v", err)
			continue
		}
		if text != "" {
			processed = append(processed, text)
		}
	}
	plain := strings.Join(processed, " ")
	msg.ProcessedPlainText = &plain
	return nil
}

// removeVoicePlaceholderTextComponents 移除适配器随语音片段附带的文本占位。
//
// 对应 Python：_remove_voice_placeholder_text_components。
func (p *MessageProcessor) removeVoicePlaceholderTextComponents(msg *datamodel.SessionMessage) {
	if msg == nil || msg.RawMessage == nil {
		return
	}
	hasVoice := false
	for _, component := range msg.RawMessage.Components {
		if _, ok := component.(*datamodel.VoiceComponent); ok {
			hasVoice = true
			break
		}
	}
	if !hasVoice {
		return
	}
	filtered := msg.RawMessage.Components[:0]
	for _, component := range msg.RawMessage.Components {
		if text, ok := component.(*datamodel.TextComponent); ok {
			if strings.EqualFold(strings.TrimSpace(text.Text), "[voice]") {
				continue
			}
		}
		filtered = append(filtered, component)
	}
	msg.RawMessage.Components = filtered
}

func (p *MessageProcessor) processSingleComponent(
	ctx context.Context,
	component datamodel.Component,
	idContentMap *MsgIDMapping,
	recursionDepth int,
	opts ProcessOptions,
) (string, error) {
	// 防御「装着 nil 指针的组件」。
	//
	// 接口里的 nil 指针（component == nil 判不出来）在类型分支里解引用会直接
	// 空指针崩溃，例如 case *datamodel.TextComponent 里访问 c.Text。
	// 这里统一先挡掉，避免整条消息因为一个坏组件崩掉。
	if isNilComponent(component) {
		return "", nil
	}
	switch c := component.(type) {
	case *datamodel.TextComponent:
		return c.Text, nil

	case *datamodel.ImageComponent:
		return p.processImageComponent(ctx, c, opts)

	case *datamodel.EmojiComponent:
		return p.processEmojiComponent(ctx, c, opts)

	case *datamodel.AtComponent:
		return p.processAtComponent(c), nil

	case *datamodel.VoiceComponent:
		return p.processVoiceComponent(ctx, c, opts)

	case *datamodel.FileComponent:
		return c.ToPlainText(), nil

	case *datamodel.ReplyComponent:
		return p.processReplyComponent(ctx, c, idContentMap)

	case *datamodel.ForwardNodeComponent:
		return p.processForwardComponent(ctx, c, idContentMap, recursionDepth+1, opts)

	default:
		return "", fmt.Errorf("暂时不支持的消息组件类型: %T", component)
	}
}

// processImageComponent 处理图片组件。
//
// 对应 Python：process_image_component。
func (p *MessageProcessor) processImageComponent(ctx context.Context, component *datamodel.ImageComponent, opts ProcessOptions) (string, error) {
	if normalized := strings.TrimSpace(component.Content); normalized != "" {
		component.Content = normalized
		return normalized, nil
	}
	if p.imageProvider == nil {
		return "", nil
	}
	desc, err := p.imageProvider.GetImageDescription(ctx, component.BinaryData, opts.EnableHeavyMediaAnalysis)
	if err != nil {
		return "", fmt.Errorf("获取图片描述失败: %w", err)
	}
	content := ""
	if desc != "" {
		content = "[图片：" + desc + "]"
	}
	component.Content = content
	component.BinaryData = nil // 处理完就丢掉二进制数据，节省内存
	return content, nil
}

// processEmojiComponent 处理表情包组件。
//
// 对应 Python：process_emoji_component。
func (p *MessageProcessor) processEmojiComponent(ctx context.Context, component *datamodel.EmojiComponent, opts ProcessOptions) (string, error) {
	if normalized := strings.TrimSpace(component.Content); normalized != "" {
		component.Content = normalized
		return normalized, nil
	}
	content := "[表情包]"
	if p.emojiProvider != nil {
		desc, err := p.emojiProvider.GetEmojiDescription(ctx, component.BinaryData, opts.EnableHeavyMediaAnalysis)
		if err == nil && desc != "" {
			content = "[表情包: " + desc + "]"
		}
	}
	component.Content = content
	component.BinaryData = nil
	return content, nil
}

// processAtComponent 处理 @ 组件。
//
// 对应 Python：process_at_component。
func (p *MessageProcessor) processAtComponent(component *datamodel.AtComponent) string {
	if component.TargetUserCardname != nil && *component.TargetUserCardname != "" {
		return "@" + *component.TargetUserCardname
	}
	if component.TargetUserNickname != nil && *component.TargetUserNickname != "" {
		return "@" + *component.TargetUserNickname
	}
	return "@" + component.TargetUserID
}

// processVoiceComponent 处理语音组件。
//
// 对应 Python：process_voice_component。
func (p *MessageProcessor) processVoiceComponent(ctx context.Context, component *datamodel.VoiceComponent, opts ProcessOptions) (string, error) {
	if normalized := strings.TrimSpace(component.Content); normalized != "" {
		component.Content = normalized
		return normalized, nil
	}
	if !opts.EnableVoiceTranscription {
		component.Content = "[语音消息]"
		return component.Content, nil
	}
	if p.voiceProvider == nil {
		component.Content = "[语音消息]"
		return component.Content, nil
	}
	text, err := p.voiceProvider.Transcribe(ctx, component.BinaryData)
	if err != nil || text == "" {
		component.Content = "[语音消息，转录失败]"
		return component.Content, nil
	}
	component.Content = "[语音: " + text + "]"
	return component.Content, nil
}

// processReplyComponent 处理回复引用组件。
//
// 对应 Python：process_reply_component。
func (p *MessageProcessor) processReplyComponent(ctx context.Context, component *datamodel.ReplyComponent, idContentMap *MsgIDMapping) (string, error) {
	if component.TargetMessageContent != nil && *component.TargetMessageContent != "" &&
		component.TargetMessageSenderID != "" {
		targetName := firstNonNil(component.TargetMessageSenderCardname, component.TargetMessageSenderNickname)
		if targetName == nil || *targetName == "" {
			s := component.TargetMessageSenderID
			targetName = &s
		}
		return fmt.Sprintf("[回复了%s的消息: %s]", *targetName, *component.TargetMessageContent), nil
	}

	if entry, ok := idContentMap.Get(component.TargetMessageID); ok {
		component.TargetMessageContent = &entry.Content
		if entry.Sender.UserCardname != nil {
			component.TargetMessageSenderCardname = entry.Sender.UserCardname
		}
		if entry.Sender.UserNickname != "" {
			nickname := entry.Sender.UserNickname
			component.TargetMessageSenderNickname = &nickname
		}
		senderID := entry.Sender.UserID
		component.TargetMessageSenderID = senderID
		return fmt.Sprintf("[回复了%s的消息: %s]", senderName(entry.Sender), entry.Content), nil
	}

	if p.replyResolver != nil {
		content, sender, err := p.replyResolver.Resolve(ctx, component.TargetMessageID)
		if err == nil && content != "" {
			component.TargetMessageContent = &content
			if sender.UserCardname != nil {
				component.TargetMessageSenderCardname = sender.UserCardname
			}
			if sender.UserNickname != "" {
				nickname := sender.UserNickname
				component.TargetMessageSenderNickname = &nickname
			}
			component.TargetMessageSenderID = sender.UserID
			return fmt.Sprintf("[回复了%s的消息: %s]", senderName(sender), content), nil
		}
	}

	if component.TargetMessageContent != nil && *component.TargetMessageContent != "" {
		return fmt.Sprintf("[回复了一条作者未核验的消息: %s]", *component.TargetMessageContent), nil
	}
	return "[回复了一条消息，但原消息已无法访问]", nil
}

// processForwardComponent 处理合并转发组件。
//
// 对应 Python：process_forward_component。
func (p *MessageProcessor) processForwardComponent(
	ctx context.Context,
	component *datamodel.ForwardNodeComponent,
	idContentMap *MsgIDMapping,
	recursionDepth int,
	opts ProcessOptions,
) (string, error) {
	if component == nil {
		return "", nil
	}
	forwardTexts := make([]string, 0, len(component.ForwardComponents))
	prefix := strings.Repeat("-", recursionDepth*2)
	for _, nodeComponent := range component.ForwardComponents {
		if nodeComponent == nil {
			continue
		}
		text, err := p.processSingleComponent(ctx, nodeComponent, idContentMap, recursionDepth, opts)
		if err != nil {
			p.log.Errorf("处理转发消息组件时发生错误: %v", err)
			continue
		}
		senderName := "未知用户"
		if component.Sender != nil {
			if component.Sender.UserCardname != nil && *component.Sender.UserCardname != "" {
				senderName = *component.Sender.UserCardname
			} else if component.Sender.UserNickname != "" {
				senderName = component.Sender.UserNickname
			} else if component.Sender.UserID != "" {
				senderName = component.Sender.UserID
			}
		}
		forwardTexts = append(forwardTexts, prefix+" 【"+senderName+"】: "+text)
	}
	return "【合并转发消息: \n" + strings.Join(forwardTexts, "\n") + "\n】", nil
}

// isNilComponent 判断组件是否为 nil。
//
// 需要同时处理两种 nil：
//   - 接口本身就是 nil（component == nil）；
//   - 接口里装着 nil 指针（typed-nil，例如 (*TextComponent)(nil)）。
//
// 后者用 == 比较判不出来，但一旦在类型分支里解引用就会空指针崩溃。
func isNilComponent(component datamodel.Component) bool {
	if component == nil {
		return true
	}
	switch c := component.(type) {
	case *datamodel.TextComponent:
		return c == nil
	case *datamodel.ImageComponent:
		return c == nil
	case *datamodel.EmojiComponent:
		return c == nil
	case *datamodel.AtComponent:
		return c == nil
	case *datamodel.VoiceComponent:
		return c == nil
	case *datamodel.FileComponent:
		return c == nil
	case *datamodel.LinkComponent:
		return c == nil
	case *datamodel.ReplyComponent:
		return c == nil
	case *datamodel.ForwardNodeComponent:
		return c == nil
	default:
		// 未知实现无法判断内部指针是否为空，交给调用方自行处理。
		return false
	}
}

func firstNonNil(values ...*string) *string {
	for _, v := range values {
		if v != nil && *v != "" {
			return v
		}
	}
	return nil
}

func senderName(sender datamodel.UserInfo) string {
	if sender.UserCardname != nil && *sender.UserCardname != "" {
		return *sender.UserCardname
	}
	if sender.UserNickname != "" {
		return sender.UserNickname
	}
	return sender.UserID
}
