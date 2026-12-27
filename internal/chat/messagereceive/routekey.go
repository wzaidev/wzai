// Package messagereceive 移植 Python 版 src/chat/message_receive/*。
//
// 负责会话管理（ChatManager）、入站消息处理（ChatBot 主链路）、
// 消息组件转文本、图片压缩与统一发送抽象。
package messagereceive

import (
	"strings"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// RouteKey 是平台路由元数据。
//
// 对应 Python：src/platform_io/route_key_factory.py 的 RouteKey。
type RouteKey struct {
	Platform  string
	AccountID string
	Scope     string
}

// RouteResolver 从消息中解析路由元数据。
//
// Python 版由 RouteKeyFactory.from_session_message 实现；Go 版抽成接口，
// 避免本包依赖尚未移植完成的 platformio。
type RouteResolver interface {
	ResolveMessage(msg *datamodel.SessionMessage) RouteKey
}

// DefaultRouteResolver 读取消息顶层字段，并兼容 additional_config 中的路由键。
type DefaultRouteResolver struct{}

// ResolveMessage 实现 RouteResolver。
func (DefaultRouteResolver) ResolveMessage(msg *datamodel.SessionMessage) RouteKey {
	if msg == nil {
		return RouteKey{}
	}
	key := RouteKey{Platform: msg.Platform}
	if msg.AccountID != nil {
		key.AccountID = strings.TrimSpace(*msg.AccountID)
	}
	if msg.Scope != nil {
		key.Scope = strings.TrimSpace(*msg.Scope)
	}
	cfg := msg.MessageInfo.AdditionalConfig
	if key.AccountID == "" {
		key.AccountID = firstConfigString(cfg, "account_id", "platform_io_account_id", "bot_account_id")
	}
	if key.Scope == "" {
		key.Scope = firstConfigString(cfg, "scope", "platform_io_scope", "route_scope")
	}
	return key
}

func firstConfigString(cfg map[string]any, keys ...string) string {
	if cfg == nil {
		return ""
	}
	for _, key := range keys {
		value, ok := cfg[key]
		if !ok || value == nil {
			continue
		}
		if s, ok := value.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}
