package messagereceive

import (
	"context"
	"errors"
	"testing"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// mockImageProvider 是测试用 ImageDescriptionProvider。
type mockImageProvider struct {
	desc string
	err  error
}

func (m *mockImageProvider) GetImageDescription(ctx context.Context, imageBytes []byte, waitForBuild bool) (string, error) {
	return m.desc, m.err
}

// mockEmojiProvider 是测试用 EmojiDescriptionProvider。
type mockEmojiProvider struct {
	desc string
	err  error
}

func (m *mockEmojiProvider) GetEmojiDescription(ctx context.Context, emojiBytes []byte, waitForBuild bool) (string, error) {
	return m.desc, m.err
}

// mockVoiceProvider 是测试用 VoiceTranscriptionProvider。
type mockVoiceProvider struct {
	text string
	err  error
}

func (m *mockVoiceProvider) Transcribe(ctx context.Context, voiceBytes []byte) (string, error) {
	return m.text, m.err
}

// mockReplyResolver 是测试用 ReplyResolver。
type mockReplyResolver struct {
	content string
	sender  datamodel.UserInfo
	err     error
}

func (m *mockReplyResolver) Resolve(ctx context.Context, messageID string) (string, datamodel.UserInfo, error) {
	return m.content, m.sender, m.err
}

func TestMessageProcessor_TextComponent(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	msg := buildTestSessionMessage("你好")
	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil || *msg.ProcessedPlainText != "你好" {
		t.Fatalf("纯文本应原样返回, 实际 %v", msg.ProcessedPlainText)
	}
}

func TestMessageProcessor_ImageComponent(t *testing.T) {
	p := NewMessageProcessor(
		&mockImageProvider{desc: "一张猫的图片"},
		nil, nil, nil, nil, "",
	)
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: []byte("img")}})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{EnableHeavyMediaAnalysis: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil {
		t.Fatal("应设置处理后的文本")
	}
}

func TestMessageProcessor_ImageComponent_Cached(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{Content: "已识别的图片"}})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil || *msg.ProcessedPlainText != "已识别的图片" {
		t.Fatalf("已缓存的图片应直接使用描述, 实际 %v", msg.ProcessedPlainText)
	}
}

func TestMessageProcessor_EmojiComponent(t *testing.T) {
	p := NewMessageProcessor(
		nil,
		&mockEmojiProvider{desc: "开心"},
		nil, nil, nil, "",
	)
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.EmojiComponent{ByteComponent: datamodel.ByteComponent{BinaryData: []byte("emoji")}})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{EnableHeavyMediaAnalysis: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil {
		t.Fatal("应设置处理后的文本")
	}
}

func TestMessageProcessor_VoiceComponent(t *testing.T) {
	p := NewMessageProcessor(nil, nil, &mockVoiceProvider{text: "你好"}, nil, nil, "")
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.VoiceComponent{ByteComponent: datamodel.ByteComponent{BinaryData: []byte("voice")}})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{EnableVoiceTranscription: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil {
		t.Fatal("应设置处理后的文本")
	}
}

func TestMessageProcessor_VoiceComponent_Disabled(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.VoiceComponent{ByteComponent: datamodel.ByteComponent{BinaryData: []byte("voice")}})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{EnableVoiceTranscription: false})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil || *msg.ProcessedPlainText != "[语音消息]" {
		t.Fatalf("未启用转写时应返回占位, 实际 %v", msg.ProcessedPlainText)
	}
}

func TestMessageProcessor_RemoveVoicePlaceholder(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.TextComponent{Text: "[voice]"})
	seq.Add(&datamodel.VoiceComponent{ByteComponent: datamodel.ByteComponent{Content: "已转录"}})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// [voice] 占位应被移除。
	if msg.ProcessedPlainText == nil {
		t.Fatal("应设置处理后的文本")
	}
}

func TestMessageProcessor_ReplyComponent_Cached(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	targetContent := "原消息内容"
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.ReplyComponent{
		TargetMessageID:       "r1",
		TargetMessageContent:  &targetContent,
		TargetMessageSenderID: "u1",
	})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil {
		t.Fatal("应设置处理后的文本")
	}
}

func TestMessageProcessor_ReplyComponent_Resolver(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil,
		&mockReplyResolver{content: "解析的内容", sender: datamodel.UserInfo{UserID: "u2", UserNickname: "nick2"}},
		nil, "",
	)
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.ReplyComponent{TargetMessageID: "r2"})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil {
		t.Fatal("应设置处理后的文本")
	}
}

func TestMessageProcessor_ReplyComponent_NotFound(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil,
		&mockReplyResolver{err: errors.New("not found")},
		nil, "",
	)
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.ReplyComponent{TargetMessageID: "r3"})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil {
		t.Fatal("应设置处理后的文本")
	}
	if *msg.ProcessedPlainText != "[回复了一条消息，但原消息已无法访问]" {
		t.Fatalf("未找到时应返回无法访问提示, 实际 %q", *msg.ProcessedPlainText)
	}
}

func TestMessageProcessor_AtComponent(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	nickname := "某人"
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.AtComponent{TargetUserID: "u1", TargetUserNickname: &nickname})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil || *msg.ProcessedPlainText != "@某人" {
		t.Fatalf("@ 组件应渲染为 @某人, 实际 %v", msg.ProcessedPlainText)
	}
}

func TestMessageProcessor_AtComponent_FallbackToID(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.AtComponent{TargetUserID: "u1"})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil || *msg.ProcessedPlainText != "@u1" {
		t.Fatalf("无昵称时应回退到 ID, 实际 %v", msg.ProcessedPlainText)
	}
}

func TestMessageProcessor_FileComponent(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.FileComponent{Name: "doc.pdf", Size: "1MB"})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil {
		t.Fatal("应设置处理后的文本")
	}
}

func TestMessageProcessor_NilMessage(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	err := p.Process(context.Background(), nil, ProcessOptions{})
	if err == nil {
		t.Fatal("nil 消息应返回错误")
	}
}

func TestMessageProcessor_ForwardComponent(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")
	innerSeq := datamodel.NewMessageSequence()
	innerSeq.Add(&datamodel.TextComponent{Text: "转发内容"})
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.ForwardNodeComponent{
		ForwardComponents: []datamodel.Component{innerSeq.Components[0]},
	})
	msg := &datamodel.SessionMessage{RawMessage: seq}

	err := p.Process(context.Background(), msg, ProcessOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ProcessedPlainText == nil {
		t.Fatal("应设置处理后的文本")
	}
}

func TestSessionMessageToMai(t *testing.T) {
	msg := buildTestSessionMessage("你好")
	msg.ProcessedPlainText = strPtr("你好")
	mai := sessionMessageToMai(msg)
	if mai.PlainText != "你好" {
		t.Fatalf("PlainText 应为 你好, 实际 %q", mai.PlainText)
	}
	if !mai.IsPrivateMessage {
		t.Fatal("应为私聊消息")
	}
}

func TestApplyMaiToSession(t *testing.T) {
	msg := buildTestSessionMessage("原始")
	msg.ProcessedPlainText = strPtr("原始")
	mai := sessionMessageToMai(msg)
	mai.PlainText = "修改后"
	applyMaiToSession(mai, msg)
	// 未设置 ModifyFlags 时不应修改。
	if *msg.ProcessedPlainText != "原始" {
		t.Fatalf("未标记修改时不应改变, 实际 %q", *msg.ProcessedPlainText)
	}
}
