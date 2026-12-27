// Package drivers 的入站/出站报文编解码测试。
//
// parseInboundPayload / buildOutboundPayload 未导出，因此使用同包测试；
// 对应 Python 版 drivers/legacy_driver.py 的 maim_message 兼容格式。
package drivers

import (
	"context"
	"strings"
	"testing"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/platformio"
	"github.com/stretchr/testify/require"
)

// TestParseInboundPayloadGroupMessage 验证群聊报文（文本 + @ + 引用 + 图片）
// 被完整转换为 SessionMessage。
func TestParseInboundPayloadGroupMessage(t *testing.T) {
	payload := []byte(`{
	  "message_info": {
	    "platform": "qq",
	    "message_id": "msg-1",
	    "time": 1700000000.5,
	    "user_info": {"user_id": "u1", "user_nickname": "阿尼克", "user_cardname": "卡片名"},
	    "group_info": {"group_id": "g1", "group_name": "测试群"},
	    "additional_config": {"self_id": "bot-1", "connection_id": "conn-1"}
	  },
	  "message_segment": [
	    {"type": "text", "data": "你好 "},
	    {"type": "at", "data": {"target_user_id": "u2", "target_user_nickname": "用户二"}},
	    {"type": "reply", "data": {"target_message_id": "m-42"}},
	    {"type": "image", "data": "aGVsbG8="}
	  ]
	}`)

	msg, err := parseInboundPayload(payload, "")
	require.NoError(t, err)
	require.Equal(t, "qq", msg.Platform)
	require.Equal(t, "msg-1", msg.MessageID)
	require.Equal(t, int64(1700000000), msg.Timestamp.Unix())
	require.Equal(t, 500000000, msg.Timestamp.Nanosecond())

	// 发送者与群组信息。
	require.Equal(t, "u1", msg.MessageInfo.UserInfo.UserID)
	require.Equal(t, "阿尼克", msg.MessageInfo.UserInfo.UserNickname)
	require.NotNil(t, msg.MessageInfo.UserInfo.UserCardname)
	require.Equal(t, "卡片名", *msg.MessageInfo.UserInfo.UserCardname)
	require.NotNil(t, msg.MessageInfo.GroupInfo)
	require.Equal(t, "g1", msg.MessageInfo.GroupInfo.GroupID)
	require.Equal(t, "测试群", msg.MessageInfo.GroupInfo.GroupName)
	require.True(t, msg.IsGroup())

	// 旧版归属字段从 additional_config 提取并回填到顶层。
	require.NotNil(t, msg.AccountID)
	require.Equal(t, "bot-1", *msg.AccountID)
	require.NotNil(t, msg.Scope)
	require.Equal(t, "conn-1", *msg.Scope)

	// 消息段转换为组件。
	require.NotNil(t, msg.RawMessage)
	require.Len(t, msg.RawMessage.Components, 4)

	text, ok := msg.RawMessage.Components[0].(*datamodel.TextComponent)
	require.True(t, ok)
	require.Equal(t, "你好 ", text.Text)

	at, ok := msg.RawMessage.Components[1].(*datamodel.AtComponent)
	require.True(t, ok)
	require.Equal(t, "u2", at.TargetUserID)
	require.NotNil(t, at.TargetUserNickname)
	require.Equal(t, "用户二", *at.TargetUserNickname)

	reply, ok := msg.RawMessage.Components[2].(*datamodel.ReplyComponent)
	require.True(t, ok)
	require.Equal(t, "m-42", reply.TargetMessageID)

	image, ok := msg.RawMessage.Components[3].(*datamodel.ImageComponent)
	require.True(t, ok)
	require.Equal(t, []byte("hello"), image.BinaryData)
	require.Equal(t, datamodel.HashBytes([]byte("hello")), image.BinaryHash)

	// 纯文本摘要包含各组件文本。
	require.NotNil(t, msg.ProcessedPlainText)
	require.Contains(t, *msg.ProcessedPlainText, "你好")
	require.Contains(t, *msg.ProcessedPlainText, "@用户二")
	require.Contains(t, *msg.ProcessedPlainText, "[回复]")
}

// TestParseInboundPayloadFallbacks 验证单段形式、平台回退、缺失消息 ID
// 自动生成与非法段类型。
func TestParseInboundPayloadFallbacks(t *testing.T) {
	// 单段形式 + 平台回退 + 缺失 message_id 自动生成。
	payload := []byte(`{"message_info":{"time":0},"message_segment":{"type":"text","data":"ping"}}`)
	msg, err := parseInboundPayload(payload, "wx")
	require.NoError(t, err)
	require.Equal(t, "wx", msg.Platform)
	require.True(t, strings.HasPrefix(msg.MessageID, "wx-"))
	require.Len(t, msg.RawMessage.Components, 1)
	require.Equal(t, "ping", msg.RawMessage.Components[0].(*datamodel.TextComponent).Text)

	// 缺少 platform 且无默认值时报错。
	_, err = parseInboundPayload([]byte(`{"message_info":{}}`), "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "platform")

	// 文本段对象形式（部分适配器包装成 {"text": "..."}）。
	payload = []byte(`{"message_info":{"platform":"qq"},"message_segment":[{"type":"text","data":{"text":"obj"}},{"type":"poke","data":{}}]}`)
	msg, err = parseInboundPayload(payload, "")
	require.NoError(t, err)
	require.Equal(t, "obj", msg.RawMessage.Components[0].(*datamodel.TextComponent).Text)
	// 未知段类型降级为占位文本。
	require.Equal(t, "[poke]", msg.RawMessage.Components[1].(*datamodel.TextComponent).Text)

	// 非法 JSON 报错。
	_, err = parseInboundPayload([]byte("{"), "")
	require.Error(t, err)

	// 时间戳为 0 时使用当前时间。
	msg, err = parseInboundPayload([]byte(`{"message_info":{"platform":"qq","message_id":"m"}}`), "")
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), msg.Timestamp, time.Minute)
}

// TestParseInboundPayloadNestedForward 验证真实 wire 报文保留嵌套转发组件树，
// 不再把 type=forward 当未知段压成 "[forward]" 文本。
func TestParseInboundPayloadNestedForward(t *testing.T) {
	payload := []byte(`{
	  "message_info": {"platform":"qq","message_id":"forward-wire"},
	  "message_segment": {
	    "type":"forward",
	    "data":[
	      {"type":"text","data":"顶层"},
	      {"type":"forward","data":[{"type":"text","data":"嵌套"}]}
	    ]
	  }
	}`)

	msg, err := parseInboundPayload(payload, "")
	require.NoError(t, err)
	require.Len(t, msg.RawMessage.Components, 1)
	root, ok := msg.RawMessage.Components[0].(*datamodel.ForwardNodeComponent)
	require.True(t, ok, "顶层必须是 ForwardNodeComponent")
	require.Len(t, root.ForwardComponents, 2)
	require.Equal(t, "顶层", root.ForwardComponents[0].(*datamodel.TextComponent).Text)
	nested, ok := root.ForwardComponents[1].(*datamodel.ForwardNodeComponent)
	require.True(t, ok, "嵌套层必须递归保留为 ForwardNodeComponent")
	require.Len(t, nested.ForwardComponents, 1)
	require.Equal(t, "嵌套", nested.ForwardComponents[0].(*datamodel.TextComponent).Text)
}

// TestBuildOutboundPayloadShape 验证出站报文结构与回复字段。
func TestBuildOutboundPayloadShape(t *testing.T) {
	single := buildOutboundPayload("sess-1",
		[]datamodel.Component{&datamodel.TextComponent{Text: "hi"}},
		platformio.OutboundOptions{ReplyTo: "m-0"})

	info, ok := single["message_info"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "sess-1", info["session_id"])
	require.Equal(t, "m-0", info["reply_to"])

	seg, ok := single["message_segment"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "text", seg["type"])
	require.Equal(t, "hi", seg["data"])

	// 多组件时 message_segment 为数组。
	multi := buildOutboundPayload("sess-2", []datamodel.Component{
		&datamodel.TextComponent{Text: "hi"},
		&datamodel.AtComponent{TargetUserID: "u2"},
	}, platformio.OutboundOptions{})
	segs, ok := multi["message_segment"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, segs, 2)
	require.Equal(t, "at", segs[1]["type"])
	require.Equal(t, map[string]any{"target_user_id": "u2"}, segs[1]["data"])

	// 未设置 ReplyTo 时不输出 reply_to 字段。
	info = multi["message_info"].(map[string]any)
	_, hasReplyTo := info["reply_to"]
	require.False(t, hasReplyTo)
}

// TestLegacyDriverDescriptorAndOfflineSend 验证旧协议驱动的描述与未连接时的发送错误。
func TestLegacyDriverDescriptorAndOfflineSend(t *testing.T) {
	driver := NewLegacyDriver(LegacyConfig{Platform: "QQ", AccountID: "bot-1"})
	desc := driver.Descriptor()
	require.Equal(t, "legacy:QQ", desc.DriverID) // DriverID 保留调用方原始写法
	require.Equal(t, platformio.DriverKindLegacy, desc.Kind)
	require.Equal(t, "qq", desc.Platform)
	require.Equal(t, "bot-1", desc.AccountID)
	require.False(t, driver.Healthy())

	// 未建立连接时发送必须报错，而不是静默丢弃。
	_, err := driver.SendOutbound(context.Background(), "qq:bot-1", nil, platformio.OutboundOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "适配器未连接")
}
