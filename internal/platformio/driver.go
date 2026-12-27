package platformio

import (
	"context"
	"strings"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// MustRouteKeyDesc 构造驱动描述符（driver_id 与 platform 已确定非空时使用）。
func MustRouteKeyDesc(platform string, accountID, scope *string, kind DriverKind, driverID string) DriverDescriptor {
	desc, err := NewDriverDescriptor(driverID, kind, platform)
	if err != nil {
		return DriverDescriptor{DriverID: driverID, Kind: kind, Platform: platform, Metadata: map[string]any{}}
	}
	if accountID != nil {
		desc.AccountID = strings.TrimSpace(*accountID)
	}
	if scope != nil {
		desc.Scope = strings.TrimSpace(*scope)
	}
	return desc
}

// Driver 是平台收发驱动的统一接口。
//
// 对应 Python：types.py 中 PlatformIODriver 的抽象协议。
// legacy 驱动（WebSocket 连接远端适配器）与 plugin 驱动（插件回调）均实现该接口。
type Driver interface {
	// Descriptor 返回驱动描述，用于注册表与路由。
	Descriptor() DriverDescriptor
	// Start 启动驱动（连接/监听等）。重复调用应当是幂等的。
	Start(ctx context.Context) error
	// Stop 停止驱动并释放连接。重复调用应当是幂等的。
	Stop(ctx context.Context) error
	// SendOutbound 投递一条出站消息到平台。
	// 返回平台侧消息 ID（平台不回传时返回内部 ID）。
	SendOutbound(ctx context.Context, sessionID string, components []datamodel.Component, opts OutboundOptions) (string, error)
	// Healthy 返回驱动当前是否可用。
	Healthy() bool
}

// OutboundOptions 控制出站投递行为。
type OutboundOptions struct {
	// ReplyTo 是被回复的目标消息 ID（平台语义）。
	ReplyTo string
	// SkipRateLimit 跳过平台侧限速（系统消息等）。
	SkipRateLimit bool
	// PlatformMessageID 上游已生成的平台消息 ID（回执匹配）。
	PlatformMessageID *string
	// Metadata 附加元数据，驱动可自行解释。
	Metadata map[string]any
}

// InboundHandler 处理一条规范化后的入站消息。
//
// 对应 Python：manager.py 中 InboundDispatcher 概念；
// 应用层会把 chat.Bot 流水线注册到这里。
type InboundHandler func(ctx context.Context, msg *datamodel.SessionMessage)

// EnvelopeHandler 处理一条原始入站信封（未转换为 SessionMessage）。
type EnvelopeHandler func(ctx context.Context, envelope *InboundMessageEnvelope)
