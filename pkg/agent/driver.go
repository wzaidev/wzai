package agent

// 本文件实现宿主桥接用的平台驱动：aperson 的出站消息经此回到宿主 Sender。
//
// 路由：agent 用 MD5 session_id 标识会话，驱动维护 session_id → Target 映射
// （入站时登记），SendOutbound 据此还原群聊/私聊目标。

import (
	"context"
	"fmt"
	"strings"
	"sync"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/platformio"
)

// bridgeDeliveryError 把桥接驱动的错误包成**结构化的投递结果**
// （contracts.DeliveryError），让上层分得出"确定没送到"与"可能已送到"。
//
// 为什么桥接驱动也要分类：它把出站消息交给**宿主**的 Sender，
// 宿主的失败语义（超时 = 可能已送达）只有宿主知道 —— 但宿主若只返回
// 一个光秃秃的 error，这一层就会把它判成"结果未知"⇒ 不重发 ⇒ 丢消息。
// 所以这里**优先采用宿主错误里已有的结构化判定**，没有才按文本兜底。
func bridgeDeliveryError(outcome contracts.DeliveryOutcome, cause error) error {
	if outcome.Reason == "" && cause != nil {
		outcome.Reason = contracts.RedactSensitive(cause.Error())
	}
	var inner error
	if cause != nil {
		inner = &bridgeRedactedError{
			msg:   contracts.RedactSensitive(cause.Error()),
			cause: cause,
		}
	}
	return &contracts.DeliveryError{Outcome: outcome, Err: inner}
}

// bridgeRedactedError 是**对外文本已脱敏**、但保留原始错误链的错误。
type bridgeRedactedError struct {
	msg   string
	cause error
}

// Error 返回脱敏后的错误文本。
func (e *bridgeRedactedError) Error() string { return e.msg }

// Unwrap 返回原始错误，保留错误链。
func (e *bridgeRedactedError) Unwrap() error { return e.cause }

// bridgeOutcomeNotSent 构造"确定没送到"的投递结果。
func bridgeOutcomeNotSent(reason string, retryable bool) contracts.DeliveryOutcome {
	return contracts.DeliveryOutcome{
		Kind:      contracts.DeliveryFailedDefinite,
		Reason:    reason,
		Retryable: retryable,
	}
}

// bridgeClassifyError 从宿主错误里取出结构化的投递结果。
//
// 宿主若已经分类过（contracts.DeliveryError）⇒ 直接采用它的判断
// （宿主最懂那次投递的具体情况）。
//
// 否则走 **platformio.ClassifyDeliveryError**（公开入口）——
// 刻意**不**直接用 contracts.ClassifyDeliveryError：
// 走 platformio 那一层才能让**宿主裸 error** 这条路被**计入启发式计数**
// （那是最大的兜底来源，必须可见 ⇒ 见 platformio.DeliveryHeuristicCount）✓。
func bridgeClassifyError(err error) contracts.DeliveryOutcome {
	if outcome, ok := contracts.DeliveryOutcomeOf(err); ok && outcome.Kind != "" {
		return outcome
	}
	return platformio.ClassifyDeliveryError(err)
}

// ⚠️ **分段正文的暂存不在这里** ✓（这是本文件最重要的一条口径）：
//
// 续传需要「这条消息一共几段、其中几段**已经确认送达**」——
// 这两个数字只有**投递服务**（internal/services/send）知道：
// 驱动在投递服务**下游**，一次 `SendOutbound` 只看得见**当前这一段**
// （投递服务是**逐段**调它的）⇒ 驱动暂存出来的段引用与投递服务的
// 分段进度**对不上**（⇒ 续传必然 fail closed ✗）。
//
// ⇒ 暂存**只存一份**（在投递服务）✓：内存与口径都一致 ✓
//（两处都存 = 双份暂存 = 内存翻倍 + 口径打架 ✗✗）。
//
// 驱动这一侧只负责：把失败的结构化结果（SegmentRefs / ResumeToken）
// **原样往上带** ✓ —— 它由投递服务填好（contracts.DeliveryError）✓。

// bridgeDriver 把平台 IO 的出站请求转发给宿主 Sender。
type bridgeDriver struct {
	sender Sender
	desc   platformio.DriverDescriptor

	mu      sync.RWMutex
	targets map[string]Target
}

// newBridgeDriver 构造桥接驱动。
func newBridgeDriver(adapter, botID string, sender Sender) *bridgeDriver {
	adapter = strings.ToLower(strings.TrimSpace(adapter))
	botID = strings.TrimSpace(botID)
	driverID := "wzai." + adapter
	if botID != "" {
		driverID += "." + botID
	}
	account := botID
	scope := ""
	return &bridgeDriver{
		sender:  sender,
		desc:    platformio.MustRouteKeyDesc(adapter, &account, &scope, platformio.DriverKindPlugin, driverID),
		targets: map[string]Target{},
	}
}

// Descriptor 返回驱动描述。
func (d *bridgeDriver) Descriptor() platformio.DriverDescriptor {
	if d == nil {
		return platformio.DriverDescriptor{}
	}
	return d.desc
}

// Start 是幂等的空操作（宿主已完成连接）。
func (d *bridgeDriver) Start(context.Context) error { return nil }

// Stop 清理会话目标映射。
func (d *bridgeDriver) Stop(context.Context) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	d.targets = map[string]Target{}
	d.mu.Unlock()
	return nil
}

// Healthy 在 Sender 存在时视为可用。
func (d *bridgeDriver) Healthy() bool { return d != nil && d.sender != nil }

// rememberTarget 登记 session_id → 投递目标。
func (d *bridgeDriver) rememberTarget(sessionID string, target Target) {
	if d == nil || sessionID == "" {
		return
	}
	d.mu.Lock()
	// 零值 bridgeDriver 的 targets 为 nil，写入会 panic
	// （"assignment to entry in nil map"）—— 按需初始化。
	if d.targets == nil {
		d.targets = map[string]Target{}
	}
	d.targets[sessionID] = target
	d.mu.Unlock()
}

// targetFor 查找会话目标。
func (d *bridgeDriver) targetFor(sessionID string) (Target, bool) {
	if d == nil {
		return Target{}, false
	}
	d.mu.RLock()
	target, ok := d.targets[sessionID]
	d.mu.RUnlock()
	return target, ok
}

// SendOutbound 把内部组件序列翻译为宿主消息并投递。
func (d *bridgeDriver) SendOutbound(ctx context.Context, sessionID string, components []datamodel.Component, opts platformio.OutboundOptions) (string, error) {
	if d == nil || d.sender == nil {
		// 没有 Sender 就没有投递路径，直接返回错误而不是空指针 panic。
		err := fmt.Errorf("agent: 桥接驱动未绑定 Sender")
		return "", bridgeDeliveryError(
			bridgeOutcomeNotSent("桥接驱动未绑定 Sender", false),
			err,
		)
	}
	target, ok := d.targetFor(sessionID)
	if !ok {
		// 目标没登记 ⇒ 请求根本没发出去 ⇒ 确定未送达。
		err := fmt.Errorf("会话 %s 没有登记投递目标（宿主应先注入该会话的入站消息）", sessionID)
		return "", bridgeDeliveryError(
			bridgeOutcomeNotSent("会话没有登记投递目标", false),
			err,
		)
	}
	lastID := ""
	// 已成功发出的组件数（分段进度）。
	sent := 0

	// ① 先把组件**全部**翻译成宿主消息（此时还没发出去）。
	//
	// 为什么先翻译完：失败时要报出「这条消息一共几段」（Total），
	// 才知道前几段到底送出去了没有 ⇒ 整条能不能重发 / 能不能续传 ✓。
	msgs := make([]OutboundMessage, 0, len(components))
	for _, comp := range components {
		msg := OutboundMessage{}
		switch typed := comp.(type) {
		case *datamodel.TextComponent:
			msg.Text = typed.Text
		case *datamodel.ImageComponent:
			msg.ImageData = typed.BinaryData
			msg.Mime = "image/png"
		case *datamodel.EmojiComponent:
			msg.ImageData = typed.BinaryData
			msg.Mime = "image/png"
		default:
			if comp == nil {
				continue
			}
			msg.Text = comp.ToPlainText()
		}
		if msg.Text == "" && len(msg.ImageData) == 0 {
			continue
		}
		msgs = append(msgs, msg)
	}
	if len(msgs) == 0 {
		return "", nil
	}
	// 只有第一条**实际发出的**消息带 ReplyTo（空组件不占第一段）。
	msgs[0].ReplyTo = opts.ReplyTo

	// 总段数（分段总数）。
	total := len(msgs)

	// ② 逐段发送。
	for _, msg := range msgs {
		id, err := d.sender.Send(ctx, target, msg)
		if err != nil {
			// 聚合分段进度：前组件已发出 ⇒ 整条 ambiguous（禁止整条重发）。
			outcome := bridgeClassifyError(err)
			outcome.Segments = sent
			outcome.Total = total
			if sent > 0 {
				outcome.Kind = contracts.DeliveryFailedAmbiguous
				outcome.Retryable = false
				if outcome.Reason == "" {
					outcome.Reason = "部分投递：前段已送达，整条不可重发"
				}
			}
			// ⚠️ **这里不暂存正文** ✓ —— 暂存在**投递服务**那一侧（唯一一份 ✓）。
			// 投递服务会把 SegmentRefs + ResumeToken 填进 outcome，
			// 并把它**原样带上来**（宿主看到的错误里就带着续传材料 ✓）。
			return lastID, bridgeDeliveryError(outcome, err)
		}
		sent++
		if id != "" {
			lastID = id
		}
	}
	return lastID, nil
}
