// Manager 的单元测试：驱动注册、出站路由、回执记录、入站去重与生命周期幂等。
package platformio

import (
	"context"
	"sync"
	"testing"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/stretchr/testify/require"
)

// fakeDriver 是用于测试的 Driver 实现，记录调用次数与会话 ID。
type fakeDriver struct {
	mu         sync.Mutex
	desc       DriverDescriptor
	healthy    bool
	startErr   error
	sendErr    error
	externalID string
	startCalls int
	stopCalls  int
	sendCalls  int
	sessions   []string
}

// newFakeDriver 按平台/账号构造一个默认健康、返回固定外部 ID 的假驱动。
func newFakeDriver(driverID, platform, accountID string) *fakeDriver {
	account := accountID
	scope := ""
	return &fakeDriver{
		desc:       MustRouteKeyDesc(platform, &account, &scope, DriverKindLegacy, driverID),
		healthy:    true,
		externalID: "ext-" + driverID,
	}
}

func (d *fakeDriver) Descriptor() DriverDescriptor { return d.desc }

func (d *fakeDriver) Start(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.startCalls++
	return d.startErr
}

func (d *fakeDriver) Stop(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopCalls++
	return nil
}

func (d *fakeDriver) SendOutbound(_ context.Context, sessionID string, _ []datamodel.Component, _ OutboundOptions) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sendCalls++
	d.sessions = append(d.sessions, sessionID)
	if d.sendErr != nil {
		return "", d.sendErr
	}
	return d.externalID, nil
}

func (d *fakeDriver) Healthy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.healthy
}

func (d *fakeDriver) setHealthy(healthy bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.healthy = healthy
}

func (d *fakeDriver) counts() (starts, stops, sends int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startCalls, d.stopCalls, d.sendCalls
}

// TestManagerSendOutboundRoutesAndRecordsReceipt 验证出站按路由键选中驱动并写入回执索引。
func TestManagerSendOutboundRoutesAndRecordsReceipt(t *testing.T) {
	ctx := context.Background()
	manager := NewManager()
	driver := newFakeDriver("drv-1", "QQ", "bot-1")
	require.NoError(t, manager.RegisterDriver(ctx, driver))
	require.Equal(t, 1, manager.Registry().Count())
	require.True(t, manager.SendRoutes().HasBindingForDriver(MustRouteKey("qq", "bot-1", ""), "drv-1"))
	require.True(t, manager.ReceiveRoutes().HasBindingForDriver(MustRouteKey("qq", "bot-1", ""), "drv-1"))

	externalID, err := manager.SendOutbound(ctx, "qq:bot-1",
		[]datamodel.Component{&datamodel.TextComponent{Text: "你好"}},
		OutboundOptions{ReplyTo: "m-0"})
	require.NoError(t, err)
	require.Equal(t, "ext-drv-1", externalID)

	driver.mu.Lock()
	sessions := append([]string{}, driver.sessions...)
	driver.mu.Unlock()
	require.Equal(t, []string{"qq:bot-1"}, sessions)

	// 回执按外部消息 ID 索引，状态为已发送。
	receipt, ok := manager.Tracker().GetReceiptByExternalID("ext-drv-1")
	require.True(t, ok)
	require.Equal(t, DeliverySent, receipt.Status)
	require.Equal(t, "drv-1", receipt.DriverID)
	require.Equal(t, "qq", receipt.RouteKey.Platform)
	require.Equal(t, "bot-1", receipt.RouteKey.AccountID)
	require.NotEmpty(t, receipt.InternalMessageID)

	// 重复注册同一驱动报错。
	require.Error(t, manager.RegisterDriver(ctx, driver))
}

// TestManagerSendOutboundFallback 验证精确路由不可用时回退到更宽泛的绑定，
// 以及全部候选不可用时的错误。
func TestManagerSendOutboundFallback(t *testing.T) {
	ctx := context.Background()
	manager := NewManager()
	specific := newFakeDriver("drv-1", "qq", "bot-1") // 绑定 {qq, bot-1}
	fallback := newFakeDriver("drv-2", "qq", "")      // 绑定 {qq}
	require.NoError(t, manager.RegisterDriver(ctx, specific))
	require.NoError(t, manager.RegisterDriver(ctx, fallback))

	// 精确绑定的驱动不可用时回退到平台级绑定。
	specific.setHealthy(false)
	externalID, err := manager.SendOutbound(ctx, "qq:bot-1", nil, OutboundOptions{})
	require.NoError(t, err)
	require.Equal(t, "ext-drv-2", externalID)

	// 所有候选都不可用时报错。
	fallback.setHealthy(false)
	_, err = manager.SendOutbound(ctx, "qq:bot-1", nil, OutboundOptions{})
	require.Error(t, err)

	// 没有任何绑定时报错。
	_, err = manager.SendOutbound(ctx, "wx:nobody", nil, OutboundOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "出站驱动绑定")
}

// TestManagerAcceptInboundDeduplicates 验证入站消息去重与分发。
func TestManagerAcceptInboundDeduplicates(t *testing.T) {
	ctx := context.Background()
	manager := NewManager()
	var mu sync.Mutex
	var received []*datamodel.SessionMessage
	manager.SetInboundHandler(func(_ context.Context, msg *datamodel.SessionMessage) {
		mu.Lock()
		defer mu.Unlock()
		received = append(received, msg)
	})

	key := MustRouteKey("qq", "bot-1", "")
	envelope := &InboundMessageEnvelope{
		RouteKey:          key,
		DriverID:          "drv-1",
		DriverKind:        DriverKindLegacy,
		ExternalMessageID: stringPtr("ext-msg-1"),
		SessionMessage:    &datamodel.SessionMessage{MessageID: "m-1", Platform: "qq"},
	}
	require.True(t, manager.AcceptInbound(ctx, envelope))
	// 同一外部消息 ID 重复投递被去重拦截。
	require.False(t, manager.AcceptInbound(ctx, envelope))
	mu.Lock()
	require.Len(t, received, 1)
	mu.Unlock()

	// 不同外部消息 ID 正常分发。
	envelope.ExternalMessageID = stringPtr("ext-msg-2")
	require.True(t, manager.AcceptInbound(ctx, envelope))
	mu.Lock()
	require.Len(t, received, 2)
	mu.Unlock()

	// 缺少 SessionMessage 的信封被丢弃。
	require.False(t, manager.AcceptInbound(ctx, &InboundMessageEnvelope{
		RouteKey:          key,
		ExternalMessageID: stringPtr("ext-msg-3"),
	}))
	// nil 信封直接忽略。
	require.False(t, manager.AcceptInbound(ctx, nil))
	// 没有注册处理器时丢弃。
	require.False(t, NewManager().AcceptInbound(ctx, envelope))
}

// TestManagerStartStopIdempotent 验证 Start / Stop 重复调用只触发一次驱动生命周期。
func TestManagerStartStopIdempotent(t *testing.T) {
	ctx := context.Background()
	manager := NewManager()
	driver := newFakeDriver("drv-1", "qq", "bot-1")
	require.NoError(t, manager.RegisterDriver(ctx, driver))

	// 注册时管理器尚未启动，驱动不会被拉起。
	starts, stops, _ := driver.counts()
	require.Equal(t, 0, starts)

	require.NoError(t, manager.Start(ctx))
	require.NoError(t, manager.Start(ctx))
	starts, _, _ = driver.counts()
	require.Equal(t, 1, starts)

	require.NoError(t, manager.Stop(ctx))
	require.NoError(t, manager.Stop(ctx))
	_, stops, _ = driver.counts()
	require.Equal(t, 1, stops)

	// 启动后注册的驱动会被立即拉起。
	late := newFakeDriver("drv-2", "qq", "bot-2")
	require.NoError(t, manager.Start(ctx))
	require.NoError(t, manager.RegisterDriver(ctx, late))
	lateStarts, _, _ := late.counts()
	require.Equal(t, 1, lateStarts)
}

// TestManagerUnregisterDriver 验证注销驱动时清理路由绑定。
func TestManagerUnregisterDriver(t *testing.T) {
	ctx := context.Background()
	manager := NewManager()
	driver := newFakeDriver("drv-1", "qq", "bot-1")
	require.NoError(t, manager.RegisterDriver(ctx, driver))

	require.NotNil(t, manager.UnregisterDriver(ctx, "drv-1"))
	require.Equal(t, 0, manager.Registry().Count())
	require.Empty(t, manager.SendRoutes().ListBindings(nil))
	require.Empty(t, manager.ReceiveRoutes().ListBindings(nil))
	_, stops, _ := driver.counts()
	require.Equal(t, 1, stops)

	// 不存在的驱动返回 nil。
	require.Nil(t, manager.UnregisterDriver(ctx, "drv-1"))
}

// TestBuildInboundDedupeKey 验证去重键的优先级与作用域前缀。
func TestBuildInboundDedupeKey(t *testing.T) {
	key := MustRouteKey("qq", "bot-1", "scope-1")
	envelope := &InboundMessageEnvelope{
		RouteKey:          key,
		DedupeKey:         stringPtr("dedupe"),
		ExternalMessageID: stringPtr("ext"),
		SessionMessage:    &datamodel.SessionMessage{MessageID: "m-1"},
	}
	require.Equal(t, "qq:bot-1:scope-1:dedupe", buildInboundDedupeKey(envelope))

	// 没有显式 DedupeKey 时使用外部消息 ID。
	envelope.DedupeKey = nil
	require.Equal(t, "qq:bot-1:scope-1:ext", buildInboundDedupeKey(envelope))

	// 两者都没有时使用会话消息 ID。
	envelope.ExternalMessageID = nil
	require.Equal(t, "qq:bot-1:scope-1:m-1", buildInboundDedupeKey(envelope))

	// 全部为空时返回空串（调用方据此跳过去重）。
	envelope.SessionMessage = nil
	require.Empty(t, buildInboundDedupeKey(envelope))
	require.Empty(t, buildInboundDedupeKey(nil))
}

// TestManagerSessionRouteResolver 验证注入 session_id → 路由解析器后，
// 出站可以按 MD5 会话 ID 反查平台并命中对应驱动。
func TestManagerSessionRouteResolver(t *testing.T) {
	ctx := context.Background()
	manager := NewManager()
	driver := newFakeDriver("drv-qq", "qq", "bot-1")
	require.NoError(t, manager.RegisterDriver(ctx, driver))

	// 未注入解析器时，MD5 形式的 session_id 无法路由。
	const hashed = "9f86d081884c7d659a2feaa0c55ad015" // 任意摘要
	_, err := manager.SendOutbound(ctx, hashed, nil, OutboundOptions{})
	require.Error(t, err)

	// 注入解析器后同一 session_id 可正常投递。
	manager.SetSessionRouteResolver(func(sessionID string) (string, string, string) {
		if sessionID != hashed {
			return "", "", ""
		}
		return "qq", "bot-1", ""
	})
	externalID, err := manager.SendOutbound(ctx, hashed, nil, OutboundOptions{})
	require.NoError(t, err)
	require.Equal(t, "ext-drv-qq", externalID)

	// 解析器返回空平台时退回 "platform[:account[:scope]]" 字面量约定。
	manager.SetSessionRouteResolver(func(string) (string, string, string) { return "", "", "" })
	_, err = manager.SendOutbound(ctx, "qq:bot-1", nil, OutboundOptions{})
	require.NoError(t, err)
}

// TestSplitSessionRoute 验证 sessionID 到路由段的分割规则。
func TestSplitSessionRoute(t *testing.T) {
	platform, account, scope := splitSessionRoute("qq:bot-1:scope-1")
	require.Equal(t, "qq", platform)
	require.Equal(t, "bot-1", account)
	require.Equal(t, "scope-1", scope)

	platform, account, scope = splitSessionRoute("qq:bot-1")
	require.Equal(t, "qq", platform)
	require.Equal(t, "bot-1", account)
	require.Empty(t, scope)

	platform, account, scope = splitSessionRoute("qq")
	require.Equal(t, "qq", platform)
	require.Empty(t, account)
	require.Empty(t, scope)
}
