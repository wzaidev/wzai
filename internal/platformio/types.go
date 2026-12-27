// Package platformio 移植 Python 版 src/platform_io/*。
//
// 本包是平台 IO 中间层：负责路由键（RouteKey）、驱动注册表、发送/接收
// 路由表、入站去重、出站回执跟踪、适配器名单策略与驱动生命周期管理。
// 对应 Python 文件：
//
//	types.py / route_key_factory.py / registry.py / routing.py / manager.py
//	adapter_policy.py / dedupe.py / outbound_tracker.py / avatar.py
package platformio

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
)

// DriverKind 是底层收发驱动类型枚举。
//
// 对应 Python：types.py 的 DriverKind。
type DriverKind string

// 驱动类型常量。
const (
	// DriverKindLegacy 是旧 maim_message 兼容链路。
	DriverKindLegacy DriverKind = "legacy"
	// DriverKindPlugin 是插件消息网关链路。
	DriverKindPlugin DriverKind = "plugin"
	// DriverKindLocal 是本地/内置链路（WebUI、控制台等）。
	DriverKindLocal DriverKind = "local"
)

// DeliveryStatus 是统一出站回执状态枚举。
//
// 对应 Python：types.py 的 DeliveryStatus。
type DeliveryStatus string

// 投递状态常量。
const (
	// DeliveryPending 表示投递尚未完成。
	DeliveryPending DeliveryStatus = "pending"
	// DeliverySent 表示投递成功。
	DeliverySent DeliveryStatus = "sent"
	// DeliveryFailed 表示投递失败。
	DeliveryFailed DeliveryStatus = "failed"
	// DeliveryDropped 表示因策略原因被丢弃（未尝试投递）。
	DeliveryDropped DeliveryStatus = "dropped"
)

// RouteKey 是用于 Platform IO 路由决策的唯一键。
//
// 对应 Python：types.py 的 RouteKey（frozen dataclass）。
//
// 路由解析会按照“从最具体到最宽泛”的顺序回退，这样可以自然支持按账号、
// 自定义 scope 等更细粒度的归属控制。
//
// 说明：Python 的 account_id / scope 是 Optional[str]，None 与空串在语义上
// 等价（构造时会把空串规范化为 None）。Go 版用空字符串表示 Python 的 None，
// 以便 RouteKey 可直接作为 map 键使用。
type RouteKey struct {
	Platform  string
	AccountID string
	Scope     string
}

// NewRouteKey 构造并规范化路由键。
//
// 对应 Python：RouteKey.__post_init__。platform 会去空白并转小写；
// account_id / scope 会去空白，空值规范化为“不存在”。
//
// 当 platform 规范化后为空时返回错误（Python 抛 ValueError）。
func NewRouteKey(platform string, accountID, scope *string) (RouteKey, error) {
	normalizedPlatform := strings.ToLower(strings.TrimSpace(platform))
	if normalizedPlatform == "" {
		return RouteKey{}, fmt.Errorf("RouteKey.platform 不能为空")
	}
	key := RouteKey{Platform: normalizedPlatform}
	if accountID != nil {
		key.AccountID = strings.TrimSpace(*accountID)
	}
	if scope != nil {
		key.Scope = strings.TrimSpace(*scope)
	}
	return key, nil
}

// NormalizeRouteKey 以字符串参数构造规范化路由键。
//
// 这是 NewRouteKey 的便捷包装：空字符串等价于 Python 的 None。
func NormalizeRouteKey(platform, accountID, scope string) (RouteKey, error) {
	return NewRouteKey(platform, stringPtrOrNil(accountID), stringPtrOrNil(scope))
}

// MustRouteKey 与 NormalizeRouteKey 相同，但 platform 为空时返回零值。
//
// 仅在确定 platform 非空的内部路径使用。
func MustRouteKey(platform, accountID, scope string) RouteKey {
	key, err := NormalizeRouteKey(platform, accountID, scope)
	if err != nil {
		return RouteKey{Platform: strings.ToLower(strings.TrimSpace(platform))}
	}
	return key
}

// IsZero 判断路由键是否为空。
func (k RouteKey) IsZero() bool { return k == RouteKey{} }

// HasAccount 判断是否带有账号维度。
func (k RouteKey) HasAccount() bool { return k.AccountID != "" }

// HasScope 判断是否带有额外作用域维度。
func (k RouteKey) HasScope() bool { return k.Scope != "" }

// ResolutionOrder 返回从最具体到最宽泛的路由匹配顺序。
//
// 对应 Python：RouteKey.resolution_order。
func (k RouteKey) ResolutionOrder() []RouteKey {
	keys := make([]RouteKey, 0, 4)
	keys = append(keys, k)

	switch {
	case k.AccountID != "" && k.Scope != "":
		keys = append(keys,
			RouteKey{Platform: k.Platform, AccountID: k.AccountID},
			RouteKey{Platform: k.Platform, Scope: k.Scope},
		)
	case k.AccountID != "":
		keys = append(keys, RouteKey{Platform: k.Platform})
	case k.Scope != "":
		keys = append(keys, RouteKey{Platform: k.Platform})
	}

	defaultKey := RouteKey{Platform: k.Platform}
	for _, existing := range keys {
		if existing == defaultKey {
			return keys
		}
	}
	return append(keys, defaultKey)
}

// DedupeScope 生成跨驱动共享的去重作用域字符串。
//
// 对应 Python：RouteKey.to_dedupe_scope，格式为 “platform:account:scope“，
// 缺失的维度用 “*“ 占位。
func (k RouteKey) DedupeScope() string {
	accountID := k.AccountID
	if accountID == "" {
		accountID = "*"
	}
	scope := k.Scope
	if scope == "" {
		scope = "*"
	}
	return fmt.Sprintf("%s:%s:%s", k.Platform, accountID, scope)
}

// String 实现 fmt.Stringer，输出与 Python dataclass repr 近似的形式。
func (k RouteKey) String() string {
	return fmt.Sprintf("RouteKey(platform=%q, account_id=%q, scope=%q)", k.Platform, k.AccountID, k.Scope)
}

// DriverDescriptor 描述一个已注册的 Platform IO 驱动。
//
// 对应 Python：types.py 的 DriverDescriptor（frozen dataclass）。
type DriverDescriptor struct {
	// DriverID 是 Broker 层内全局唯一的驱动标识。
	DriverID string
	// Kind 是驱动实现类型。
	Kind DriverKind
	// Platform 是驱动负责的平台名称（已转小写）。
	Platform string
	// AccountID 是可选的账号 ID 或 self ID。
	AccountID string
	// Scope 是可选的额外路由作用域。
	Scope string
	// PluginID 是插件适配器对应的插件 ID。
	PluginID string
	// Metadata 预留给路由策略或观测能力的额外驱动元数据。
	Metadata map[string]any
}

// NewDriverDescriptor 构造并规范化驱动描述。
//
// 对应 Python：DriverDescriptor.__post_init__。driver_id / platform 为空时报错。
func NewDriverDescriptor(driverID string, kind DriverKind, platform string) (DriverDescriptor, error) {
	trimmedID := strings.TrimSpace(driverID)
	trimmedPlatform := strings.ToLower(strings.TrimSpace(platform))
	if trimmedID == "" {
		return DriverDescriptor{}, fmt.Errorf("DriverDescriptor.driver_id 不能为空")
	}
	if trimmedPlatform == "" {
		return DriverDescriptor{}, fmt.Errorf("DriverDescriptor.platform 不能为空")
	}
	if kind == "" {
		kind = DriverKindLegacy
	}
	return DriverDescriptor{
		DriverID: trimmedID,
		Kind:     kind,
		Platform: trimmedPlatform,
		Metadata: map[string]any{},
	}, nil
}

// Normalize 规范化描述字段（用于零值描述或外部构造的结构体）。
//
// 返回规范化后的副本；driver_id / platform 为空时返回错误。
func (d DriverDescriptor) Normalize() (DriverDescriptor, error) {
	kind := d.Kind
	if kind == "" {
		kind = DriverKindLegacy
	}
	out, err := NewDriverDescriptor(d.DriverID, kind, d.Platform)
	if err != nil {
		return DriverDescriptor{}, err
	}
	out.AccountID = strings.TrimSpace(d.AccountID)
	out.Scope = strings.TrimSpace(d.Scope)
	out.PluginID = strings.TrimSpace(d.PluginID)
	if d.Metadata != nil {
		out.Metadata = d.Metadata
	}
	return out, nil
}

// RouteKey 构造该驱动默认代表的路由键。
//
// 对应 Python：DriverDescriptor.route_key。
func (d DriverDescriptor) RouteKey() RouteKey {
	return RouteKey{
		Platform:  strings.ToLower(strings.TrimSpace(d.Platform)),
		AccountID: strings.TrimSpace(d.AccountID),
		Scope:     strings.TrimSpace(d.Scope),
	}
}

// RouteBinding 表示一条从路由键到驱动的绑定关系。
//
// 对应 Python：types.py 的 RouteBinding（frozen dataclass）。
type RouteBinding struct {
	// RouteKey 是该绑定覆盖的路由键。
	RouteKey RouteKey
	// DriverID 是拥有该路由的驱动 ID。
	DriverID string
	// DriverKind 是绑定驱动的类型。
	DriverKind DriverKind
	// Priority 是同一路由键存在多条绑定时使用的相对优先级。
	Priority int
	// Metadata 是预留给未来路由策略的额外元数据。
	Metadata map[string]any
}

// NewRouteBinding 构造并校验路由绑定。
//
// 对应 Python：RouteBinding.__post_init__。
func NewRouteBinding(routeKey RouteKey, driverID string, kind DriverKind, priority int) (RouteBinding, error) {
	trimmedID := strings.TrimSpace(driverID)
	if trimmedID == "" {
		return RouteBinding{}, fmt.Errorf("RouteBinding.driver_id 不能为空")
	}
	if kind == "" {
		kind = DriverKindLegacy
	}
	return RouteBinding{
		RouteKey:   routeKey,
		DriverID:   trimmedID,
		DriverKind: kind,
		Priority:   priority,
		Metadata:   map[string]any{},
	}, nil
}

// InboundMessageEnvelope 封装一次由驱动产出的规范化入站消息。
//
// 对应 Python：types.py 的 InboundMessageEnvelope。
type InboundMessageEnvelope struct {
	// RouteKey 是该入站消息解析出的路由键。
	RouteKey RouteKey
	// DriverID 是产出该消息的驱动 ID。
	DriverID string
	// DriverKind 是产出该消息的驱动类型。
	DriverKind DriverKind
	// ExternalMessageID 是平台侧消息 ID，用于去重。
	ExternalMessageID *string
	// DedupeKey 是显式去重键（平台侧没有稳定 message_id 时由驱动提供）。
	DedupeKey *string
	// SessionMessage 是已经完成规范化的会话消息。
	SessionMessage *datamodel.SessionMessage
	// Payload 是原始字典载荷，供延迟转换或调试使用。
	Payload map[string]any
	// Metadata 是额外入站元数据，例如连接信息或追踪上下文。
	Metadata map[string]any
	// ReceivedAt 是主程序接收入站消息的本机时间。
	ReceivedAt *time.Time
}

// DeliveryReceipt 表示一次出站投递尝试的统一结果。
//
// 对应 Python：types.py 的 DeliveryReceipt。
type DeliveryReceipt struct {
	// InternalMessageID 是 Broker 跟踪的内部 SessionMessage.message_id。
	InternalMessageID string
	// RouteKey 是本次投递使用的路由键。
	RouteKey RouteKey
	// Status 是规范化后的投递状态。
	Status DeliveryStatus
	// DriverID 是实际处理该投递的驱动 ID。
	DriverID string
	// DriverKind 是实际处理该投递的驱动类型。
	DriverKind DriverKind
	// ExternalMessageID 是驱动或适配器返回的平台侧消息 ID。
	ExternalMessageID string
	// Error 是投递失败时的错误信息（已脱敏）。
	Error string
	// Metadata 是回执、时间戳或平台特有信息的额外元数据。
	Metadata map[string]any

	// DeliveryKind 是这次投递的**确定性分类**（contracts.DeliveryKind）。
	//
	// 为什么 Status 不够用：DeliveryStatus 只有 sent / failed / dropped，
	// 分不出「**确定没送到**」（可以重发）与「**可能已经送到**」
	// （重发会让用户收到两条一样的消息）。事后查回执决定能不能重发时，
	// 缺这个字段就只能瞎猜 ⇒ 要么重发出重复消息，要么不重发而丢消息。
	//
	// 取值：sent / skipped / failed_definite / failed_ambiguous；
	// 空串表示"未分类"（旧数据或未经过分类的路径）。
	//
	// ⚠️ **兼容性**：这是**新增**字段，零值（空串）表示"未分类" ⇒
	// 老回执、老的消费方（只读 Status）行为**完全不变** ✓。
	DeliveryKind string `json:"delivery_kind,omitempty"`
	// Retryable 表示这次失败属于**瞬时**错误（限流 / 5xx / 网络抖动）。
	//
	// 与 DeliveryKind **正交**：超时底层是瞬时的（Retryable=true），
	// 但投递结果不确定（failed_ambiguous）⇒ 依然**不能**重发。
	//
	// ⚠️ **兼容性**：新增字段，零值 false ⇒ 老回执语义不变 ✓。
	Retryable bool `json:"retryable,omitempty"`
	// DeliveryReason 是这次投递结果的人类可读原因（**已脱敏**，不含凭据）。
	//
	// ⚠️ **兼容性**：新增字段，零值空串 ⇒ 老回执语义不变 ✓。
	DeliveryReason string `json:"delivery_reason,omitempty"`
}

// IsSuccess 判断回执是否成功。
func (r DeliveryReceipt) IsSuccess() bool { return r.Status == DeliverySent }

// CanResend 判断这次投递是否**允许安全地重发**。
//
// 规则（Hermes 口径）：**确定未投递**才允许重发。
//
//   - failed_definite + 瞬时错误 ⇒ 可以重发；
//   - failed_ambiguous ⇒ **绝不重发**（可能已经送到了）；
//   - 未分类（DeliveryKind 为空）⇒ **不重发**（fail closed）。
func (r DeliveryReceipt) CanResend() bool {
	return r.DeliveryKind == string(contracts.DeliveryFailedDefinite) && r.Retryable
}

// DeliveryBatch 表示一次广播式出站投递的批量结果。
//
// 对应 Python：types.py 的 DeliveryBatch。
type DeliveryBatch struct {
	// InternalMessageID 是内部消息 ID。
	InternalMessageID string
	// RouteKey 是本次投递使用的路由键。
	RouteKey RouteKey
	// Receipts 是各条路由的独立投递回执列表。
	Receipts []DeliveryReceipt
}

// SentReceipts 返回全部发送成功的回执。
func (b DeliveryBatch) SentReceipts() []DeliveryReceipt {
	out := make([]DeliveryReceipt, 0, len(b.Receipts))
	for _, receipt := range b.Receipts {
		if receipt.Status == DeliverySent {
			out = append(out, receipt)
		}
	}
	return out
}

// FailedReceipts 返回全部未发送成功的回执（失败或被丢弃）。
func (b DeliveryBatch) FailedReceipts() []DeliveryReceipt {
	out := make([]DeliveryReceipt, 0, len(b.Receipts))
	for _, receipt := range b.Receipts {
		if receipt.Status != DeliverySent {
			out = append(out, receipt)
		}
	}
	return out
}

// HasSuccess 返回当前批量投递是否至少命中一条成功回执。
func (b DeliveryBatch) HasSuccess() bool {
	for _, receipt := range b.Receipts {
		if receipt.Status == DeliverySent {
			return true
		}
	}
	return false
}

// stringPtrOrNil 把空字符串转换为 nil 指针，用于对齐 Python 的 Optional[str]。
func stringPtrOrNil(value string) *string {
	if value == "" {
		return nil
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// stringPtr 返回指向给定字符串的指针（包括空串）。
func stringPtr(value string) *string { return &value }

// newID 生成 32 位十六进制随机标识，用于内部消息 ID。
func newID() string {
	buf := make([]byte, 16)
	if _, err := randomBytes(buf); err != nil {
		// 随机源不可用时退化为时间戳，保证调用方仍能拿到非空 ID。
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
