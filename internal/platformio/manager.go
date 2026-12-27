package platformio

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/contracts"
)

// Manager 是 Platform IO 的总管理器。
//
// 对应 Python：manager.py 的 PlatformIOManager：
//   - 维护驱动注册表与收/发两张路由表；
//   - 入站去重后调度到 InboundHandler；
//   - 出站按 RouteKey.ResolutionOrder 匹配驱动投递；
//   - 记录投递状态。
type Manager struct {
	mu sync.RWMutex

	registry   *DriverRegistry
	sendRoutes *RouteTable
	recvRoutes *RouteTable
	deduper    *MessageDeduplicator
	tracker    *OutboundTracker
	policy     *AdapterPolicy
	avatar     *AvatarProvider

	inboundHandler InboundHandler
	sessionRoute   SessionRouteResolver
	started        bool
	log            *logger.Logger
}

// SessionRouteResolver 把 session_id 反查为路由三元组。
//
// session_id 是 MD5 摘要，无法反向解析（见 splitSessionRoute 的说明），
// 因此由知道会话归属的应用层（chat_manager / db.ChatSession）注入解析函数。
// 返回空 platform 表示解析失败，此时退回 "platform[:account[:scope]]" 字面量约定。
type SessionRouteResolver func(sessionID string) (platform, accountID, scope string)

// NewManager 创建 Platform IO 管理器。
func NewManager() *Manager {
	deduper, err := NewMessageDeduplicator(10*time.Minute, 10000)
	if err != nil {
		// 内存去重器创建失败属于程序性错误，直接panic可接受；这里保守处理。
		deduper, _ = NewMessageDeduplicator(time.Minute, 1024)
	}
	tracker, _ := NewOutboundTracker(10 * time.Minute)
	return &Manager{
		registry:   NewDriverRegistry(),
		sendRoutes: NewRouteTable(),
		recvRoutes: NewRouteTable(),
		deduper:    deduper,
		tracker:    tracker,
		policy:     NewAdapterPolicy(),
		avatar:     NewAvatarProvider(),
		log:        logger.Get("platform_io"),
	}
}

// Registry 返回驱动注册表。
func (m *Manager) Registry() *DriverRegistry { return m.registry }

// SendRoutes 返回出站路由表。
func (m *Manager) SendRoutes() *RouteTable { return m.sendRoutes }

// ReceiveRoutes 返回入站路由表。
func (m *Manager) ReceiveRoutes() *RouteTable { return m.recvRoutes }

// Deduplicator 返回入站去重器。
func (m *Manager) Deduplicator() *MessageDeduplicator { return m.deduper }

// Tracker 返回出站执行追踪器。
func (m *Manager) Tracker() *OutboundTracker { return m.tracker }

// Policy 返回适配器策略管理器。
func (m *Manager) Policy() *AdapterPolicy { return m.policy }

// Avatar 返回头像提供者。
func (m *Manager) Avatar() *AvatarProvider { return m.avatar }

// SetInboundHandler 注册入站消息处理器。
func (m *Manager) SetInboundHandler(handler InboundHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inboundHandler = handler
}

// SetSessionRouteResolver 注册 session_id → 路由三元组的解析函数。
//
// 对应 Python：manager.py 里 send_message 直接携带 route_key；Go 版只有
// session_id，需要应用层（聊天流保存 platform/account/scope）提供反查。
func (m *Manager) SetSessionRouteResolver(resolver SessionRouteResolver) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionRoute = resolver
}

// resolveSessionRoute 解析会话对应的路由键：优先应用层解析器，
// 其次 "platform[:account[:scope]]" 字面量约定。
func (m *Manager) resolveSessionRoute(sessionID string) (string, string, string) {
	m.mu.RLock()
	resolver := m.sessionRoute
	m.mu.RUnlock()
	if resolver != nil {
		if platform, account, scope := resolver(sessionID); platform != "" {
			return platform, account, scope
		}
	}
	return splitSessionRoute(sessionID)
}

// Start 启动全部已注册驱动。
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	m.started = true
	drivers := m.registry.List("", "")
	m.mu.Unlock()

	for _, driver := range drivers {
		if err := driver.Start(ctx); err != nil {
			m.log.Errorf("驱动 %s 启动失败: %v", driver.Descriptor().DriverID, err)
		} else {
			m.log.Infof("驱动 %s (%s) 已启动", driver.Descriptor().DriverID, driver.Descriptor().Kind)
		}
	}
	return nil
}

// Stop 停止全部驱动。
func (m *Manager) Stop(ctx context.Context) error {
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return nil
	}
	m.started = false
	drivers := m.registry.List("", "")
	m.mu.Unlock()

	for _, driver := range drivers {
		if err := driver.Stop(ctx); err != nil {
			m.log.Warnf("驱动 %s 停止失败: %v", driver.Descriptor().DriverID, err)
		}
	}
	return nil
}

// RegisterDriver 注册并启动一个驱动；同时按其默认路由键绑定收发路由。
func (m *Manager) RegisterDriver(ctx context.Context, driver Driver) error {
	desc, err := driver.Descriptor().Normalize()
	if err != nil {
		return err
	}
	if err := m.registry.Register(withDescriptor(driver, desc)); err != nil {
		return err
	}
	key := desc.RouteKey()
	if !key.IsZero() {
		m.sendRoutes.Bind(RouteBinding{RouteKey: key, DriverID: desc.DriverID, DriverKind: desc.Kind})
		m.recvRoutes.Bind(RouteBinding{RouteKey: key, DriverID: desc.DriverID, DriverKind: desc.Kind})
	}
	if m.isStarted() {
		return driver.Start(ctx)
	}
	return nil
}

// isStarted 读取管理器启动状态（必须持锁，避免与 Start/Stop 的写竞争）。
func (m *Manager) isStarted() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.started
}

// UnregisterDriver 停止并移除驱动，返回被移除的驱动。
func (m *Manager) UnregisterDriver(ctx context.Context, driverID string) Driver {
	driver := m.registry.Unregister(driverID)
	if driver == nil {
		return nil
	}
	m.sendRoutes.RemoveBindingsByDriver(driverID)
	m.recvRoutes.RemoveBindingsByDriver(driverID)
	if err := driver.Stop(ctx); err != nil {
		m.log.Warnf("驱动 %s 停止失败: %v", driverID, err)
	}
	return driver
}

// AcceptInbound 处理一条入站信封：去重 → 转换 → 分发。
//
// 对应 Python：manager.py 的 accept_inbound / _schedule_inbound_dispatch。
// 返回 false 表示消息被去重或无处理器。
func (m *Manager) AcceptInbound(ctx context.Context, envelope *InboundMessageEnvelope) bool {
	if envelope == nil {
		return false
	}
	handler := m.getInboundHandler()
	if handler == nil {
		m.log.Warnf("收到入站消息但没有注册处理器，已丢弃: driver=%s", envelope.DriverID)
		return false
	}

	dedupeKey := buildInboundDedupeKey(envelope)
	if dedupeKey != "" && !m.deduper.MarkSeen(dedupeKey) {
		m.log.Debugf("入站消息重复，已丢弃: key=%s", dedupeKey)
		return false
	}

	if envelope.SessionMessage != nil {
		handler(ctx, envelope.SessionMessage)
		return true
	}
	m.log.Warnf("入站信封缺少 SessionMessage，无法分发: driver=%s", envelope.DriverID)
	return false
}

func (m *Manager) getInboundHandler() InboundHandler {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.inboundHandler
}

// SendOutbound 按路由顺序投递出站消息。
//
// 对应 Python：manager.py 的 send_message。
// 实现了 services/send.PlatformSender 所需的签名。
//
// ⚠️ **跨绑定重发的红线**（本方法最重要的一条规则）：
//
// 路由候选是"从具体到宽泛"的多个绑定（精确账号 → 平台级 → 兜底）。
// 第一个绑定失败后**要不要试下一个**，取决于这次失败**确定没送到**还是
// **可能已经送到**：
//
//   - failed_definite（限流 / 5xx / 网络抖动 / 鉴权失效 …）⇒ **确定没送到**
//     ⇒ 换下一个绑定重发是**安全**的（用户只会收到一条）；
//   - failed_ambiguous（超时 / 回执丢失 / 连接中断 …）⇒ **可能已经送到**
//     ⇒ **绝不换绑定重发** —— 用户会收到**两条**一样的消息。
//
// Hermes 口径：reference/hermes-agent-main/tools/bot_mode_dm.py:463-466
// （"the message was NOT sent; it is safe to resend"）与 :609-613
// （"Live admission outcome unknown: {cause}. Do not resend."）。
//
// 失败时返回的错误**携带结构化的投递结果**（contracts.DeliveryError），
// 于是上层跨包边界（contracts.Sender 只返回 error）也不会丢掉这个判定。
func (m *Manager) SendOutbound(ctx context.Context, sessionID string, components []datamodel.Component, opts OutboundOptions) (string, error) {
	sessionRoute := MustRouteKey(m.resolveSessionRoute(sessionID))
	candidates := m.sendRoutes.ResolveBindings(sessionRoute)
	if len(candidates) == 0 {
		// 没有任何绑定 ⇒ 请求根本没发出去 ⇒ 确定未送达（可换绑定/换账号重发）。
		err := fmt.Errorf("没有可用于 %s 的出站驱动绑定", sessionRoute)
		return "", newPlatformDeliveryError(
			contracts.DeliveryOutcome{
				Kind:   contracts.DeliveryFailedDefinite,
				Reason: "没有可用于该会话的出站驱动绑定",
			},
			err,
		)
	}

	var lastErr error
	var lastOutcome contracts.DeliveryOutcome
	for _, binding := range candidates {
		driver := m.registry.Get(binding.DriverID)
		if driver == nil {
			// 驱动不存在 ⇒ 根本没发出去 ⇒ 确定未送达（可换绑定重发）。
			lastErr = fmt.Errorf("路由指向的驱动 %s 不存在", binding.DriverID)
			lastOutcome = contracts.DeliveryOutcome{
				Kind:   contracts.DeliveryFailedDefinite,
				Reason: "路由指向的驱动不存在",
			}
			continue
		}
		if !driver.Healthy() {
			// 驱动不可用 ⇒ 根本没发出去 ⇒ 确定未送达（可换绑定重发）。
			lastErr = fmt.Errorf("驱动 %s 当前不可用", binding.DriverID)
			lastOutcome = contracts.DeliveryOutcome{
				Kind:   contracts.DeliveryFailedDefinite,
				Reason: "驱动当前不可用",
			}
			continue
		}

		internalID := newInternalMessageID()
		if _, err := m.tracker.BeginTracking(internalID, binding.RouteKey, binding.DriverID, nil); err != nil {
			m.log.Warnf("开始追踪出站消息失败: %v", err)
		}

		externalID, err := driver.SendOutbound(ctx, sessionID, components, opts)
		status := DeliverySent
		if err != nil {
			status = DeliveryFailed
			lastErr = err
			// 分类这次失败：确定没送到，还是可能已送到？
			outcome := classifyPlatformDeliveryError(err)
			lastOutcome = outcome
			m.log.Errorf("驱动 %s 投递失败: %s（投递判定: %s）",
				binding.DriverID, contracts.RedactSensitive(err.Error()), outcome.Kind)
			m.tracker.FinishTracking(DeliveryReceipt{
				InternalMessageID: internalID,
				ExternalMessageID: externalID,
				DriverID:          binding.DriverID,
				RouteKey:          binding.RouteKey,
				DriverKind:        binding.DriverKind,
				Status:            status,
				Error:             errString(err),
				DeliveryKind:      string(outcome.Kind),
				Retryable:         outcome.Retryable,
				DeliveryReason:    outcome.Reason,
			})
			// ⚠️ 可能已送达 ⇒ **停止**，绝不换绑定重发（否则用户收到两条）。
			if outcome.Kind == contracts.DeliveryFailedAmbiguous {
				return externalID, newPlatformDeliveryError(outcome, err)
			}
			// 确定未送达 ⇒ 继续试下一个绑定（重发是安全的）。
			continue
		}
		m.tracker.FinishTracking(DeliveryReceipt{
			InternalMessageID: internalID,
			ExternalMessageID: externalID,
			DriverID:          binding.DriverID,
			RouteKey:          binding.RouteKey,
			DriverKind:        binding.DriverKind,
			Status:            status,
			Error:             errString(err),
			DeliveryKind:      string(contracts.DeliverySent),
		})
		return externalID, nil
	}
	if lastErr == nil {
		lastErr = errors.New("出站投递失败")
	}
	if lastOutcome.Kind == "" {
		lastOutcome = classifyPlatformDeliveryError(lastErr)
	}
	return "", newPlatformDeliveryError(lastOutcome, lastErr)
}

// EvaluateTargetPolicy 判断某个目标当前是否允许交互。
//
// 对应 Python：manager.py 的 evaluate_target_policy / is_target_allowed。
func (m *Manager) EvaluateTargetPolicy(routeKey RouteKey, chatType, targetID string) PolicyDecision {
	return m.policy.Evaluate(routeKey, chatType, targetID)
}

// withDescriptor 包装驱动，固定其描述符（避免实现方每次返回不同值）。
func withDescriptor(driver Driver, desc DriverDescriptor) Driver {
	return &fixedDescriptorDriver{inner: driver, desc: desc}
}

type fixedDescriptorDriver struct {
	inner Driver
	desc  DriverDescriptor
}

func (d *fixedDescriptorDriver) Descriptor() DriverDescriptor { return d.desc }
func (d *fixedDescriptorDriver) Start(ctx context.Context) error {
	return d.inner.Start(ctx)
}
func (d *fixedDescriptorDriver) Stop(ctx context.Context) error { return d.inner.Stop(ctx) }
func (d *fixedDescriptorDriver) SendOutbound(ctx context.Context, sessionID string, components []datamodel.Component, opts OutboundOptions) (string, error) {
	return d.inner.SendOutbound(ctx, sessionID, components, opts)
}
func (d *fixedDescriptorDriver) Healthy() bool { return d.inner.Healthy() }

// splitSessionRoute 从 sessionID 提取 "platform:account:scope" 形式的路由段。
//
// session_id 是 MD5 摘要，无法反向解析出平台；这里约定会话创建方在
// internal/db.ChatSession 保存 platform/account/scope，由应用层注入。
// 作为兜底，接受 "platform[:account[:scope]]" 形式的直接路由字符串。
func splitSessionRoute(sessionID string) (string, string, string) {
	parts := splitN(sessionID, ':', 3)
	switch len(parts) {
	case 3:
		return parts[0], parts[1], parts[2]
	case 2:
		return parts[0], parts[1], ""
	case 1:
		return parts[0], "", ""
	default:
		return sessionID, "", ""
	}
}

func splitN(s string, sep byte, n int) []string {
	out := make([]string, 0, n)
	start := 0
	for i := 0; i < len(s) && len(out) < n-1; i++ {
		if s[i] == sep {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

func newInternalMessageID() string {
	b := make([]byte, 8)
	if _, err := randomBytes(b); err != nil {
		// 随机源不可用时退化为时间戳+计数器，保证 ID 仍然唯一且非空。
		return fmt.Sprintf("fallback-%d-%d", time.Now().UnixNano(), atomic.AddUint64(&internalIDSequence, 1))
	}
	return hexEncode(b)
}

// internalIDSequence 是随机源不可用时的兜底自增序号。
var internalIDSequence uint64

func errString(err error) string {
	if err == nil {
		return ""
	}
	// 回执会被持久化/查询，错误文本里常带凭据（URL 里的 api_key、Bearer token、
	// DSN 密码……）⇒ 必须先脱敏再落库。
	return contracts.RedactSensitive(err.Error())
}
