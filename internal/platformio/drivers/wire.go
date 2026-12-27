package drivers

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gorilla/websocket"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/platformio"
)

// fmtErrf 是 fmt.Errorf 的短别名。
func fmtErrf(format string, args ...any) error { return fmt.Errorf(format, args...) }

// wsConn 包装 gorilla 连接，串行化写入（写操作必须单协程）。
type wsConn struct {
	conn    *websocket.Conn
	writeMu chan struct{}
	msgID   int64
}

func newWSConn(conn *websocket.Conn) *wsConn {
	lock := make(chan struct{}, 1)
	lock <- struct{}{}
	return &wsConn{conn: conn, writeMu: lock}
}

// dialWebSocket 建立 WebSocket 连接。
func dialWebSocket(ctx context.Context, url string) (*wsConn, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	conn, _, err := dialer.DialContext(ctx, url, nil)
	if err != nil {
		return nil, fmt.Errorf("连接适配器失败: %w", err)
	}
	return newWSConn(conn), nil
}

// WriteJSON 发送一条 JSON 消息，返回内部生成的消息 ID。
func (c *wsConn) WriteJSON(payload map[string]any) (string, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("序列化出站消息失败: %w", err)
	}
	<-c.writeMu
	defer func() { c.writeMu <- struct{}{} }()

	c.msgID++
	id := fmt.Sprintf("wzai-%d-%d", time.Now().UnixNano(), c.msgID)
	if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		return "", fmt.Errorf("发送消息失败: %w", err)
	}
	return id, nil
}

// Close 关闭连接。
func (c *wsConn) Close() { _ = c.conn.Close() }

// readLoop 读取消息并回调，直到连接关闭或 ctx 取消。
func readLoop(ctx context.Context, conn *wsConn, onText func(payload []byte)) error {
	go func() {
		<-ctx.Done()
		conn.Close()
	}()
	for {
		_, data, err := conn.conn.ReadMessage()
		if err != nil {
			return err
		}
		onText(data)
	}
}

// inboundWire 是 maim_message 兼容的入站报文。
type inboundWire struct {
	MessageInfo struct {
		Platform  string  `json:"platform"`
		MessageID string  `json:"message_id"`
		Time      float64 `json:"time"`
		UserInfo  struct {
			UserID       string  `json:"user_id"`
			UserNickname string  `json:"user_nickname"`
			UserCardname *string `json:"user_cardname"`
		} `json:"user_info"`
		GroupInfo *struct {
			GroupID   string `json:"group_id"`
			GroupName string `json:"group_name"`
		} `json:"group_info"`
		AdditionalConfig map[string]any `json:"additional_config"`
	} `json:"message_info"`
	MessageSegment json.RawMessage `json:"message_segment"`
	RawMessage     json.RawMessage `json:"raw_message"`
}

// parseInboundPayload 把适配器报文转换为 SessionMessage。
func parseInboundPayload(payload []byte, defaultPlatform string) (*datamodel.SessionMessage, error) {
	var wire inboundWire
	if err := json.Unmarshal(payload, &wire); err != nil {
		return nil, fmt.Errorf("解析入站 JSON 失败: %w", err)
	}
	platform := wire.MessageInfo.Platform
	if platform == "" {
		platform = defaultPlatform
	}
	if platform == "" {
		return nil, fmt.Errorf("入站消息缺少 platform")
	}

	ts := time.Now()
	if wire.MessageInfo.Time > 0 {
		sec := int64(wire.MessageInfo.Time)
		nsec := int64((wire.MessageInfo.Time - float64(sec)) * 1e9)
		ts = time.Unix(sec, nsec)
	}

	msg := &datamodel.SessionMessage{
		MessageID: wire.MessageInfo.MessageID,
		Timestamp: ts,
		Platform:  platform,
		MessageInfo: datamodel.MessageInfo{
			UserInfo: datamodel.UserInfo{
				UserID:       wire.MessageInfo.UserInfo.UserID,
				UserNickname: wire.MessageInfo.UserInfo.UserNickname,
				UserCardname: wire.MessageInfo.UserInfo.UserCardname,
			},
			AdditionalConfig: wire.MessageInfo.AdditionalConfig,
		},
		RawMessage: datamodel.NewMessageSequence(),
	}
	if wire.MessageInfo.GroupInfo != nil {
		msg.MessageInfo.GroupInfo = &datamodel.GroupInfo{
			GroupID:   wire.MessageInfo.GroupInfo.GroupID,
			GroupName: wire.MessageInfo.GroupInfo.GroupName,
		}
	}
	if wire.MessageInfo.MessageID == "" {
		msg.MessageID = fmt.Sprintf("%s-%d", platform, ts.UnixNano())
	}

	routeKey, err := platformio.RouteKeyFactory{}.FromSessionMessage(msg)
	if err != nil {
		return nil, err
	}
	if routeKey.AccountID != "" {
		account := routeKey.AccountID
		msg.AccountID = &account
	}
	if routeKey.Scope != "" {
		scope := routeKey.Scope
		msg.Scope = &scope
	}

	// 解析消息段为组件。
	components, err := decodeSegments(wire.MessageSegment)
	if err != nil {
		return nil, err
	}
	msg.RawMessage.Components = components
	plain := msg.RawMessage.PlainText()
	msg.ProcessedPlainText = &plain
	return msg, nil
}

// decodeSegments 解析 maim_message 的段结构（单段或多段 forward）。
func decodeSegments(raw json.RawMessage) ([]datamodel.Component, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var single struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &single); err == nil && single.Type != "" {
		comp, err := buildComponent(single.Type, single.Data)
		if err != nil {
			return nil, err
		}
		if comp == nil {
			return nil, nil
		}
		return []datamodel.Component{comp}, nil
	}
	var many []struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil, fmt.Errorf("解析消息段失败: %w", err)
	}
	out := make([]datamodel.Component, 0, len(many))
	for _, seg := range many {
		comp, err := buildComponent(seg.Type, seg.Data)
		if err != nil {
			return nil, err
		}
		if comp != nil {
			out = append(out, comp)
		}
	}
	return out, nil
}

// buildComponent 依据段类型构造组件。
func buildComponent(segType string, data json.RawMessage) (datamodel.Component, error) {
	switch segType {
	case "text":
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			// 部分适配器把文本包成 {"text": "..."}。
			var obj struct {
				Text string `json:"text"`
			}
			if err2 := json.Unmarshal(data, &obj); err2 != nil {
				return nil, fmt.Errorf("解析文本段失败: %w", err)
			}
			text = obj.Text
		}
		return &datamodel.TextComponent{Text: text}, nil
	case "image":
		return decodeBinaryComponent(data, func(content string, hash string, bin []byte) datamodel.Component {
			return &datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{
				Content: content, BinaryHash: hash, BinaryData: bin,
			}}
		})
	case "emoji":
		return decodeBinaryComponent(data, func(content string, hash string, bin []byte) datamodel.Component {
			return &datamodel.EmojiComponent{ByteComponent: datamodel.ByteComponent{
				Content: content, BinaryHash: hash, BinaryData: bin,
			}}
		})
	case "voice":
		return decodeBinaryComponent(data, func(content string, hash string, bin []byte) datamodel.Component {
			return &datamodel.VoiceComponent{ByteComponent: datamodel.ByteComponent{
				Content: content, BinaryHash: hash, BinaryData: bin,
			}}
		})
	case "at":
		var at struct {
			TargetUserID       string  `json:"target_user_id"`
			TargetUserNickname *string `json:"target_user_nickname"`
			TargetUserCardname *string `json:"target_user_cardname"`
		}
		if err := json.Unmarshal(data, &at); err != nil {
			return nil, fmt.Errorf("解析 @ 段失败: %w", err)
		}
		return &datamodel.AtComponent{
			TargetUserID: at.TargetUserID, TargetUserNickname: at.TargetUserNickname,
			TargetUserCardname: at.TargetUserCardname,
		}, nil
	case "reply":
		var reply struct {
			TargetMessageID string `json:"target_message_id"`
		}
		if err := json.Unmarshal(data, &reply); err != nil {
			return nil, fmt.Errorf("解析回复段失败: %w", err)
		}
		return &datamodel.ReplyComponent{TargetMessageID: reply.TargetMessageID}, nil
	case "file":
		var file datamodel.FileComponent
		if err := json.Unmarshal(data, &file); err != nil {
			return nil, fmt.Errorf("解析文件段失败: %w", err)
		}
		return &file, nil
	case "forward":
		// maim_message 的 forward.data 是消息段数组；嵌套转发仍使用同一
		// 结构，递归解码后才能保留给 view_forward_message 逐层展开。
		components, err := decodeSegments(data)
		if err != nil {
			return nil, fmt.Errorf("解析合并转发段失败: %w", err)
		}
		return &datamodel.ForwardNodeComponent{ForwardComponents: components}, nil
	default:
		// 未知段类型忽略但记录在纯文本里。
		return &datamodel.TextComponent{Text: fmt.Sprintf("[%s]", segType)}, nil
	}
}

func decodeBinaryComponent(data json.RawMessage, build func(content, hash string, bin []byte) datamodel.Component) (datamodel.Component, error) {
	// 支持两种形式：纯 base64 字符串，或 {"content":..,"binary_hash":..,"data":base64}。
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		bin, _ := datamodel.DecodeBase64Safe(s)
		return build("", datamodel.HashBytes(bin), bin), nil
	}
	var obj struct {
		Content    string `json:"content"`
		BinaryHash string `json:"binary_hash"`
		Data       string `json:"data"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("解析二进制段失败: %w", err)
	}
	bin, _ := datamodel.DecodeBase64Safe(obj.Data)
	hash := obj.BinaryHash
	if hash == "" && len(bin) > 0 {
		hash = datamodel.HashBytes(bin)
	}
	return build(obj.Content, hash, bin), nil
}

// buildOutboundPayload 构造出站报文。
func buildOutboundPayload(sessionID string, components []datamodel.Component, opts platformio.OutboundOptions) map[string]any {
	segs := make([]map[string]any, 0, len(components))
	for _, comp := range components {
		seg := comp.ToSeg()
		segs = append(segs, map[string]any{"type": seg.Type, "data": seg.Data})
	}
	var segment any
	if len(segs) == 1 {
		segment = segs[0]
	} else {
		segment = segs
	}
	info := map[string]any{"session_id": sessionID}
	if opts.ReplyTo != "" {
		info["reply_to"] = opts.ReplyTo
	}
	return map[string]any{"message_info": info, "message_segment": segment}
}
