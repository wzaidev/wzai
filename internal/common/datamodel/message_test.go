package message

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCalculateSessionID 使用独立计算的 Python/哈希等价结果校验会话 ID。
func TestCalculateSessionID(t *testing.T) {
	cases := []struct {
		name                                        string
		platform, userID, groupID, accountID, scope string
		want                                        string
	}{
		// md5("qq_account:acc_scope:scope1_g123")
		{"group-with-route", "qq", "", "g123", "acc", "scope1", "215afcff953f116021fa160658e83562"},
		// md5("qq_u456_private")
		{"private", "qq", "u456", "", "", "", "ebaba89a942678e45ae913d29c52ea20"},
		// md5("telegram_account:bot_scope:main_-100123")
		{"telegram-group", "telegram", "", "-100123", "bot", "main", "790760a6d68e7f67904cea35f981af55"},
		// md5("telegram_user789_private")
		{"telegram-private", "telegram", "user789", "", "", "", "7060afa7f8860519d5ecd33e701fbdea"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CalculateSessionID(tc.platform, tc.userID, tc.groupID, tc.accountID, tc.scope)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	_, err := CalculateSessionID("qq", "", "", "", "")
	require.Error(t, err)
}

// TestTextComponent 覆盖文本组件。
func TestTextComponent(t *testing.T) {
	c := &TextComponent{Text: "hi"}
	assert.Equal(t, "text", c.FormatName())
	assert.Equal(t, Seg{Type: "text", Data: "hi"}, c.ToSeg())
	assert.Equal(t, "hi", c.ToPlainText())

	cp, ok := c.Clone().(*TextComponent)
	require.True(t, ok)
	require.NotSame(t, c, cp)
	assert.Equal(t, "hi", cp.Text)
	cp.Text = "changed"
	assert.Equal(t, "hi", c.Text)
}

// TestAtComponent 覆盖 @ 组件的显示优先级与消息段。
func TestAtComponent(t *testing.T) {
	card := "卡片名"
	nick := "昵称"
	c := &AtComponent{TargetUserID: "u1", TargetUserNickname: &nick, TargetUserCardname: &card}
	assert.Equal(t, "at", c.FormatName())
	assert.Equal(t, "@卡片名", c.ToPlainText())
	assert.Equal(t, Seg{Type: "at", Data: map[string]any{"target_user_id": "u1"}}, c.ToSeg())

	noCard := &AtComponent{TargetUserID: "u1", TargetUserNickname: &nick}
	assert.Equal(t, "@昵称", noCard.ToPlainText())

	onlyID := &AtComponent{TargetUserID: "u1"}
	assert.Equal(t, "@u1", onlyID.ToPlainText())
}

// TestLinkComponent 覆盖链接组件。
func TestLinkComponent(t *testing.T) {
	c := &LinkComponent{URL: "https://example.com", Title: "示例"}
	assert.Equal(t, "link", c.FormatName())
	assert.Equal(t, "[链接] 示例 https://example.com", c.ToPlainText())
	assert.Equal(t, Seg{Type: "link", Data: map[string]any{"url": "https://example.com", "title": "示例"}}, c.ToSeg())

	noTitle := &LinkComponent{URL: "https://example.com"}
	assert.Equal(t, "[链接] https://example.com", noTitle.ToPlainText())
}

// TestImageComponent 覆盖图片组件的消息段、纯文本与深拷贝。
func TestImageComponent(t *testing.T) {
	c := &ImageComponent{ByteComponent: ByteComponent{BinaryData: []byte("abc")}}
	assert.Equal(t, "image", c.FormatName())
	assert.Equal(t, Seg{Type: "image", Data: base64.StdEncoding.EncodeToString([]byte("abc"))}, c.ToSeg())
	assert.Equal(t, "[图片]", c.ToPlainText())

	cp, ok := c.Clone().(*ImageComponent)
	require.True(t, ok)
	require.NotSame(t, c, cp)
	cp.BinaryData[0] = 'z'
	assert.Equal(t, []byte("abc"), c.BinaryData)
}

// TestEmojiComponent 覆盖表情组件。
func TestEmojiComponent(t *testing.T) {
	c := &EmojiComponent{ByteComponent: ByteComponent{BinaryData: []byte("ab")}}
	assert.Equal(t, "emoji", c.FormatName())
	assert.Equal(t, Seg{Type: "emoji", Data: base64.StdEncoding.EncodeToString([]byte("ab"))}, c.ToSeg())
	assert.Equal(t, "[表情]", c.ToPlainText())

	cp, ok := c.Clone().(*EmojiComponent)
	require.True(t, ok)
	cp.BinaryData[0] = 'z'
	assert.Equal(t, []byte("ab"), c.BinaryData)
}

// TestVoiceComponent 覆盖语音组件。
func TestVoiceComponent(t *testing.T) {
	c := &VoiceComponent{ByteComponent: ByteComponent{Content: "语音内容", BinaryData: []byte("v")}}
	assert.Equal(t, "voice", c.FormatName())
	assert.Equal(t, "[语音] 语音内容", c.ToPlainText())
	assert.Equal(t, Seg{Type: "voice", Data: base64.StdEncoding.EncodeToString([]byte("v"))}, c.ToSeg())

	empty := &VoiceComponent{}
	assert.Equal(t, "[语音]", empty.ToPlainText())

	cp, ok := c.Clone().(*VoiceComponent)
	require.True(t, ok)
	cp.BinaryData[0] = 'z'
	assert.Equal(t, []byte("v"), c.BinaryData)
}

// TestFileComponent 覆盖文件组件的载荷字段与纯文本。
func TestFileComponent(t *testing.T) {
	c := &FileComponent{
		Name:       "报告.pdf",
		Size:       "1024",
		URL:        "https://example.com/a.pdf",
		FileID:     "fid-1",
		MimeType:   "application/pdf",
		Base64Data: "Zm9v",
		FileRef:    "ref-1",
		Busid:      42,
	}
	assert.Equal(t, "file", c.FormatName())

	p := c.Payload()
	assert.Len(t, p, 8)
	assert.Equal(t, "报告.pdf", p["name"])
	assert.Equal(t, "1024", p["size"])
	assert.Equal(t, "https://example.com/a.pdf", p["url"])
	assert.Equal(t, "fid-1", p["file_id"])
	assert.Equal(t, "application/pdf", p["mime_type"])
	assert.Equal(t, "Zm9v", p["base64"])
	assert.Equal(t, "ref-1", p["file_ref"])
	assert.Equal(t, 42, p["busid"])

	assert.Equal(t, Seg{Type: "file", Data: p}, c.ToSeg())
	plain := c.ToPlainText()
	assert.Contains(t, plain, "[文件]")
	assert.Contains(t, plain, "报告.pdf")
	assert.Contains(t, plain, "大小: 1024")
	assert.Contains(t, plain, "类型: application/pdf")
	assert.Contains(t, plain, "file_ref: ref-1")

	empty := &FileComponent{}
	assert.Empty(t, empty.Payload())
	assert.Equal(t, "[文件]", empty.ToPlainText())

	cp, ok := c.Clone().(*FileComponent)
	require.True(t, ok)
	require.NotSame(t, c, cp)
	assert.Equal(t, c.Name, cp.Name)
}

// TestReplyComponent 覆盖回复引用组件。
func TestReplyComponent(t *testing.T) {
	content := "被引用内容"
	c := &ReplyComponent{TargetMessageID: "m1", TargetMessageContent: &content}
	assert.Equal(t, "reply", c.FormatName())
	assert.Equal(t, "[回复] 被引用内容", c.ToPlainText())
	assert.Equal(t, Seg{Type: "reply", Data: map[string]any{"target_message_id": "m1"}}, c.ToSeg())

	empty := &ReplyComponent{TargetMessageID: "m1"}
	assert.Equal(t, "[回复]", empty.ToPlainText())

	cp, ok := c.Clone().(*ReplyComponent)
	require.True(t, ok)
	require.NotSame(t, c, cp)
}

// TestForwardNodeComponent 覆盖合并转发节点。
func TestForwardNodeComponent(t *testing.T) {
	c := &ForwardNodeComponent{ForwardComponents: []Component{
		&TextComponent{Text: "a"},
		&TextComponent{Text: "b"},
	}}
	assert.Equal(t, "forward_node", c.FormatName())
	assert.Equal(t, "[合并转发: 2 条]", c.ToPlainText())

	seg := c.ToSeg()
	assert.Equal(t, "forward", seg.Type)
	segs, ok := seg.Data.([]Seg)
	require.True(t, ok)
	require.Len(t, segs, 2)
	assert.Equal(t, "text", segs[0].Type)

	cp, ok := c.Clone().(*ForwardNodeComponent)
	require.True(t, ok)
	cp.ForwardComponents[0].(*TextComponent).Text = "changed"
	assert.Equal(t, "a", c.ForwardComponents[0].(*TextComponent).Text)
}

// TestMessageSequencePlainText 覆盖组件序列的纯文本拼接。
func TestMessageSequencePlainText(t *testing.T) {
	seq := NewMessageSequence()
	assert.Equal(t, "", seq.PlainText())

	seq.Add(&TextComponent{Text: "hi"})
	seq.Add(&AtComponent{TargetUserID: "u1"})
	seq.Add(&ImageComponent{})
	assert.Equal(t, "hi @u1 [图片]", seq.PlainText())
}

// TestDecodeBase64Safe 覆盖普通、data URL、URL-safe 与非法输入。
func TestDecodeBase64Safe(t *testing.T) {
	plain := base64.StdEncoding.EncodeToString([]byte("hello"))
	got, err := DecodeBase64Safe(plain)
	require.NoError(t, err)
	assert.Equal(t, []byte("hello"), got)

	got, err = DecodeBase64Safe("data:image/png;base64," + plain)
	require.NoError(t, err)
	assert.Equal(t, []byte("hello"), got)

	// 含换行的标准 base64。
	got, err = DecodeBase64Safe("aGVs\nbG8=")
	require.NoError(t, err)
	assert.Equal(t, []byte("hello"), got)

	// URL-safe 变体（含 - 与 _）。
	raw := []byte{0xfb, 0xef, 0xbe}
	urlsafe := base64.URLEncoding.EncodeToString(raw)
	got, err = DecodeBase64Safe(urlsafe)
	require.NoError(t, err)
	assert.Equal(t, raw, got)

	_, err = DecodeBase64Safe("not base64!!!")
	require.Error(t, err)
	assert.ErrorIs(t, err, errBase64)

	got, err = DecodeBase64Safe("   ")
	require.NoError(t, err)
	assert.Nil(t, got)
}

// TestHashBytes 使用已知 SHA-256 向量校验。
func TestHashBytes(t *testing.T) {
	assert.Equal(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", HashBytes([]byte("abc")))
}
