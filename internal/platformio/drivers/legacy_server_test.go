// LegacyServerDriver（WebSocket 服务端模式）的单元测试。
//
// 用 httptest + gorilla dialer 模拟外部适配器：token 鉴权、入站分发、
// 出站回执按消息 ID 匹配、多连接轮转与优雅关停。
package drivers

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/platformio"
)

// testServerInboundPayload 是一条标准 maim_message 入站报文。
const testServerInboundPayload = `{"message_info":{"platform":"qq","message_id":"in-1","time":1700000000,` +
	`"user_info":{"user_id":"u1","user_nickname":"小明"},"group_info":{"group_id":"g1","group_name":"测试群"},` +
	`"additional_config":{"self_id":"bot-1"}},"message_segment":{"type":"text","data":"你好"}}`

// fakeAdapter 是测试用的假适配器连接。
type fakeAdapter struct {
	t    *testing.T
	conn *websocket.Conn
	sent chan map[string]any

	mu         sync.Mutex
	closeErr   error
	autoAnswer bool
}

// startServerDriver 启动服务端驱动（随机端口、关闭心跳），返回驱动与清理函数。
func startServerDriver(t *testing.T, cfg LegacyServerConfig) (*LegacyServerDriver, func()) {
	t.Helper()
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.Heartbeat = -1 // 关闭心跳，避免干扰断连判定
	if cfg.ResponseTimeout <= 0 {
		cfg.ResponseTimeout = 2 * time.Second
	}
	driver := NewLegacyServerDriver(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, driver.Start(ctx))
	t.Cleanup(func() {
		_ = driver.Stop(context.Background())
		cancel()
	})
	return driver, func() { _ = driver.Stop(context.Background()) }
}

// dial 建立一条适配器连接（token 为空时不带查询参数）。
func (d *LegacyServerDriver) dial(t *testing.T, token string) *fakeAdapter {
	t.Helper()
	return d.dialQuery(t, token, "")
}

// dialWithPlatform 建立声明了 platform 的连接（多平台路由测试用）。
func (d *LegacyServerDriver) dialWithPlatform(t *testing.T, platform string) *fakeAdapter {
	t.Helper()
	return d.dialQuery(t, "", platform)
}

// dialQuery 按 token / platform 查询参数建立连接。
func (d *LegacyServerDriver) dialQuery(t *testing.T, token, platform string) *fakeAdapter {
	t.Helper()
	url := "ws://" + d.Addr() + d.cfg.Path
	query := make([]string, 0, 2)
	if token != "" {
		query = append(query, "token="+token)
	}
	if platform != "" {
		query = append(query, "platform="+platform)
	}
	if len(query) > 0 {
		url += "?" + strings.Join(query, "&")
	}
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	conn, resp, err := dialer.Dial(url, nil)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("适配器连接失败: %v", err)
	}
	adapter := &fakeAdapter{t: t, conn: conn, sent: make(chan map[string]any, 32)}
	go adapter.pump()
	return adapter
}

// pump 持续读取帧，供 round-robin 等测试观察投递分布。
func (a *fakeAdapter) pump() {
	for {
		_ = a.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, data, err := a.conn.ReadMessage()
		if err != nil {
			a.mu.Lock()
			a.closeErr = err
			a.mu.Unlock()
			close(a.sent)
			return
		}
		var frame map[string]any
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		a.sent <- frame
	}
}

// nextFrame 取下一帧（超时即失败）。
func (a *fakeAdapter) nextFrame(timeout time.Duration) map[string]any {
	a.t.Helper()
	select {
	case frame, ok := <-a.sent:
		if !ok {
			a.t.Fatal("适配器连接已断开，未取得帧")
		}
		return frame
	case <-time.After(timeout):
		a.t.Fatal("等待适配器帧超时")
		return nil
	}
}

// write 发送一帧。
func (a *fakeAdapter) write(frame any) {
	a.t.Helper()
	data, err := json.Marshal(frame)
	require.NoError(a.t, err)
	require.NoError(a.t, a.conn.WriteMessage(websocket.TextMessage, data))
}

// waitForConns 等待服务端登记指定数量的连接。
func waitForConns(t *testing.T, d *LegacyServerDriver, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if d.ConnectionCount() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	require.FailNowf(t, "等待连接数超时", "期望 %d 条，实际 %d 条", want, d.ConnectionCount())
}

// TestLegacyServerDriverDescriptor 验证描述符与客户端驱动区分开。
func TestLegacyServerDriverDescriptor(t *testing.T) {
	driver := NewLegacyServerDriver(LegacyServerConfig{Platform: "QQ", AccountID: "bot-1"})
	desc := driver.Descriptor()
	require.Equal(t, "legacy_server:QQ", desc.DriverID)
	require.Equal(t, platformio.DriverKindLegacy, desc.Kind)
	require.Equal(t, "qq", desc.Platform)
	require.Equal(t, "bot-1", desc.AccountID)
	// 未启动时不健康，且发送必须报错。
	require.False(t, driver.Healthy())
	_, err := driver.SendOutbound(context.Background(), "qq:bot-1", nil, platformio.OutboundOptions{})
	require.ErrorIs(t, err, ErrServerNotRunning)
}

// TestLegacyServerDriverRejectsBadToken 验证 ?token= 非法时握手被 401 拒绝。
func TestLegacyServerDriverRejectsBadToken(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{
		Platform: "qq", Tokens: []string{"good-token"},
	})

	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	url := "ws://" + driver.Addr() + driver.cfg.Path

	_, resp, err := dialer.Dial(url+"?token=wrong", nil)
	require.Error(t, err)
	require.NotNil(t, resp)
	require.Equal(t, 401, resp.StatusCode)
	_ = resp.Body.Close()

	// 不带 token 同样被拒。
	_, resp, err = dialer.Dial(url, nil)
	require.Error(t, err)
	require.NotNil(t, resp)
	require.Equal(t, 401, resp.StatusCode)
	_ = resp.Body.Close()

	// 正确 token 可连接。
	adapter := driver.dial(t, "good-token")
	require.NotNil(t, adapter.conn)
	waitForConns(t, driver, 1)
	require.True(t, driver.Healthy())
}

// TestLegacyServerDriverInboundToHandler 验证入站 JSON 解析后回调处理器。
func TestLegacyServerDriverInboundToHandler(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq", Tokens: []string{"t"}})

	var mu sync.Mutex
	var envelopes []*platformio.InboundMessageEnvelope
	done := make(chan struct{}, 1)
	driver.OnEnvelope = func(_ context.Context, envelope *platformio.InboundMessageEnvelope) {
		mu.Lock()
		envelopes = append(envelopes, envelope)
		mu.Unlock()
		select {
		case done <- struct{}{}:
		default:
		}
	}

	adapter := driver.dial(t, "t")
	waitForConns(t, driver, 1)
	require.NoError(t, adapter.conn.WriteMessage(websocket.TextMessage, []byte(testServerInboundPayload)))

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("等待入站回调超时")
	}

	mu.Lock()
	require.Len(t, envelopes, 1)
	envelope := envelopes[0]
	mu.Unlock()
	msg := envelope.SessionMessage
	require.NotNil(t, msg)
	require.Equal(t, "in-1", msg.MessageID)
	require.Equal(t, "qq", msg.Platform)
	require.Equal(t, "u1", msg.MessageInfo.UserInfo.UserID)
	require.NotNil(t, msg.MessageInfo.GroupInfo)
	require.Equal(t, "g1", msg.MessageInfo.GroupInfo.GroupID)
	require.Equal(t, platformio.DriverKindLegacy, envelope.DriverKind)
	require.Equal(t, "legacy_server:qq", envelope.DriverID)
	require.Equal(t, "bot-1", envelope.RouteKey.AccountID)
	require.NotNil(t, envelope.ExternalMessageID)
	require.Equal(t, "in-1", *envelope.ExternalMessageID)
	require.NotNil(t, envelope.ReceivedAt)

	// 兼容 sys_std 包装形式（maim_message 新链 client 的出站帧样式）。
	var frame map[string]any
	require.NoError(t, json.Unmarshal([]byte(testServerInboundPayload), &frame))
	info, _ := frame["message_info"].(map[string]any)
	info["message_id"] = "in-2"
	wrapped := map[string]any{"type": "sys_std", "payload": frame}

	data, err := json.Marshal(wrapped)
	require.NoError(t, err)
	require.NoError(t, adapter.conn.WriteMessage(websocket.TextMessage, data))

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 sys_std 包装入站回调超时")
	}
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, envelopes, 2)
	require.Equal(t, "in-2", envelopes[1].SessionMessage.MessageID)
}

// TestLegacyServerDriverOutboundResolvedByID 验证出站动作帧的构造与按
// request_id 匹配的回执解析（含平台消息 ID 回传与显式失败）。
func TestLegacyServerDriverOutboundResolvedByID(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq", Tokens: []string{"t"}})
	adapter := driver.dial(t, "t")
	waitForConns(t, driver, 1)

	type result struct {
		id  string
		err error
	}
	results := make(chan result, 1)
	go func() {
		id, err := driver.SendOutbound(context.Background(), "qq:bot-1",
			[]datamodel.Component{&datamodel.TextComponent{Text: "你好"}},
			platformio.OutboundOptions{ReplyTo: "in-1"})
		results <- result{id: id, err: err}
	}()

	frame := adapter.nextFrame(3 * time.Second)
	require.Equal(t, "sys_std", frame["type"])
	require.Equal(t, "send_message", frame["action"])
	requestID, ok := frame["request_id"].(string)
	require.True(t, ok)
	require.NotEmpty(t, requestID)
	require.Equal(t, requestID, frame["message_id"])

	payload, ok := frame["payload"].(map[string]any)
	require.True(t, ok)
	info, ok := payload["message_info"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "qq:bot-1", info["session_id"])
	require.Equal(t, "in-1", info["reply_to"])
	segment, ok := payload["message_segment"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "text", segment["type"])
	require.Equal(t, "你好", segment["data"])

	// 回执按 request_id 匹配，并携带平台侧真实消息 ID。
	adapter.write(map[string]any{
		"type":       "send_response",
		"request_id": requestID,
		"status":     "ok",
		"actual_id":  "platform-42",
	})

	got := <-results
	require.NoError(t, got.err)
	require.Equal(t, "platform-42", got.id)
	require.Equal(t, 0, driver.PendingCount())

	// 适配器回报失败时 SendOutbound 返回 ErrAdapterRejected。
	failed := make(chan result, 1)
	go func() {
		id, err := driver.SendOutbound(context.Background(), "qq:bot-1",
			[]datamodel.Component{&datamodel.TextComponent{Text: "再来一条"}},
			platformio.OutboundOptions{})
		failed <- result{id: id, err: err}
	}()
	frame = adapter.nextFrame(3 * time.Second)
	requestID = frame["request_id"].(string)
	adapter.write(map[string]any{
		"type":       "send_response",
		"request_id": requestID,
		"status":     "failed",
		"error":      "平台拒绝",
	})
	got = <-failed
	require.ErrorIs(t, got.err, ErrAdapterRejected)
	require.Contains(t, got.err.Error(), "平台拒绝")
}

// TestLegacyServerDriverOutboundRoundRobin 验证两条连接按注册顺序轮转投递。
func TestLegacyServerDriverOutboundRoundRobin(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq"})
	first := driver.dial(t, "")
	second := driver.dial(t, "")
	waitForConns(t, driver, 2)

	// 未配置 token 时全部放行（对应 maim_message enable_token=False）。
	require.True(t, driver.ValidateToken(""))

	for i := 0; i < 4; i++ {
		adapter := first
		if i%2 == 1 {
			adapter = second
		}
		type result struct {
			id  string
			err error
		}
		results := make(chan result, 1)
		go func() {
			id, err := driver.SendOutbound(context.Background(), "qq:bot-1",
				[]datamodel.Component{&datamodel.TextComponent{Text: "轮转"}},
				platformio.OutboundOptions{})
			results <- result{id: id, err: err}
		}()
		frame := adapter.nextFrame(3 * time.Second)
		requestID := frame["request_id"].(string)
		adapter.write(map[string]any{"request_id": requestID, "success": true,
			"data": map[string]any{"message_id": "alt-" + requestID}})
		got := <-results
		require.NoError(t, got.err)
		require.Contains(t, got.id, "alt-")
	}
}

// TestLegacyServerDriverOutboundTimeout 验证超时返回 ErrResponseTimeout。
func TestLegacyServerDriverOutboundTimeout(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{
		Platform: "qq", ResponseTimeout: 150 * time.Millisecond,
	})
	adapter := driver.dial(t, "")
	waitForConns(t, driver, 1)

	started := time.Now()
	_, err := driver.SendOutbound(context.Background(), "qq:bot-1",
		[]datamodel.Component{&datamodel.TextComponent{Text: "无人应答"}},
		platformio.OutboundOptions{})
	require.ErrorIs(t, err, ErrResponseTimeout)
	require.Less(t, time.Since(started), 3*time.Second)
	require.Equal(t, 0, driver.PendingCount())

	// 超时的请求即使随后回传也不会留下未决项。
	frame := adapter.nextFrame(3 * time.Second)
	adapter.write(map[string]any{"request_id": frame["request_id"], "status": "ok"})
	waitForFramesDrained(t, adapter)
	require.Equal(t, 0, driver.PendingCount())
}

// TestLegacyServerDriverTargetsPlatformBySession 验证出站优先投递给“该会话
// 所属平台”的连接，并在帧里补全 receiver（对应 to_maim_message）。
func TestLegacyServerDriverTargetsPlatformBySession(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq"})

	qq := driver.dialWithPlatform(t, "qq")
	wx := driver.dialWithPlatform(t, "wx")
	waitForConns(t, driver, 2)

	// 先从 wx 连接送入一条私聊入站消息，驱动据此记住会话归属平台。
	inbound := make(chan string, 4)
	driver.OnMessage = func(_ context.Context, msg *datamodel.SessionMessage) {
		inbound <- msg.SessionID
	}
	var frame map[string]any
	require.NoError(t, json.Unmarshal([]byte(testServerInboundPayload), &frame))
	info, _ := frame["message_info"].(map[string]any)
	info["platform"] = "wx"
	info["message_id"] = "wx-1"
	delete(info, "group_info")
	payloadBytes := mustJSON(t, frame)
	require.NoError(t, wx.conn.WriteMessage(websocket.TextMessage, payloadBytes))

	msg, err := parseInboundPayload(payloadBytes, "qq")
	require.NoError(t, err)
	require.Equal(t, "wx", msg.Platform)

	// 会话 ID 由 ChatBot.ReceiveMessage 计算；驱动内部使用同一算法缓存归属。
	sessionID, err := datamodel.CalculateSessionID("wx", "u1", "", "bot-1", "")
	require.NoError(t, err)
	waitForSessionCached(t, driver, sessionID)

	got := make(chan string, 1)
	go func() {
		id, err := driver.SendOutbound(context.Background(), sessionID,
			[]datamodel.Component{&datamodel.TextComponent{Text: "回复"}},
			platformio.OutboundOptions{})
		require.NoError(t, err)
		got <- id
	}()

	// wx 连接应拿到这一帧，而不是 qq 连接（平台优先于轮转）。
	outbound := wx.nextFrame(3 * time.Second)
	payload, ok := outbound["payload"].(map[string]any)
	require.True(t, ok)
	outInfo, ok := payload["message_info"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "wx", outInfo["platform"], "出站帧需带会话所属平台")
	require.Equal(t, sessionID, outInfo["session_id"])
	require.Equal(t, "bot-1", outInfo["self_id"])
	receiver, ok := outInfo["receiver_info"].(map[string]any)
	require.True(t, ok, "私聊会话的出站帧应带 receiver_info")
	receiverUser, ok := receiver["user_info"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "u1", receiverUser["user_id"])

	requestID := outbound["request_id"].(string)
	wx.write(map[string]any{"request_id": requestID, "status": "ok"})
	require.NotEmpty(t, <-got)

	// qq 连接不应收到这条面向 wx 会话的消息。
	select {
	case unexpected := <-qq.sent:
		t.Fatalf("消息被投递到错误平台连接: %v", unexpected)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestLegacyServerDriverGroupSessionCarriesGroupInfo 验证群聊会话出站帧携带
// group_info（对应 Python receiver_info.group_info）。
func TestLegacyServerDriverGroupSessionCarriesGroupInfo(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq"})
	adapter := driver.dial(t, "")
	waitForConns(t, driver, 1)

	// 先送一条群聊入站消息，让驱动记住 group_id。
	require.NoError(t, adapter.conn.WriteMessage(websocket.TextMessage, []byte(testServerInboundPayload)))

	msg, err := parseInboundPayload([]byte(testServerInboundPayload), "qq")
	require.NoError(t, err)
	sessionID, err := datamodel.CalculateSessionID("qq", msg.MessageInfo.UserInfo.UserID,
		msg.MessageInfo.GroupInfo.GroupID, *msg.AccountID, "")
	require.NoError(t, err)
	waitForSessionCached(t, driver, sessionID)

	results := make(chan string, 1)
	go func() {
		id, err := driver.SendOutbound(context.Background(), sessionID,
			[]datamodel.Component{&datamodel.TextComponent{Text: "群消息"}},
			platformio.OutboundOptions{})
		require.NoError(t, err)
		results <- id
	}()

	frame := adapter.nextFrame(3 * time.Second)
	payload := frame["payload"].(map[string]any)
	info := payload["message_info"].(map[string]any)
	group, ok := info["group_info"].(map[string]any)
	require.True(t, ok, "群聊会话的出站帧应带 group_info")
	require.Equal(t, "g1", group["group_id"])
	require.Equal(t, "测试群", group["group_name"])
	require.Equal(t, sessionID, info["session_id"])

	requestID := frame["request_id"].(string)
	adapter.write(map[string]any{"request_id": requestID, "status": "ok"})
	require.Equal(t, requestID, <-results, "无 actual_id 时回退内部请求 ID")
}

// waitForSessionCached 等待驱动缓存好某个会话的归属（避免入站处理与出站竞争）。
func waitForSessionCached(t *testing.T, d *LegacyServerDriver, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if platform, _, _, ok := d.SessionPlatform(sessionID); ok && platform != "" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	require.FailNowf(t, "等待会话归属缓存超时", "session=%s", sessionID)
}

// mustJSON 序列化并失败即终止测试。
func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return data
}

// TestLegacyServerDriverWithManagerRoutes 复刻应用层接线（attachLegacyServer）：
// 驱动注册进 platformio.Manager，入站走 AcceptInbound（去重 + 分发），
// 出站按会话平台命中补绑的路由。
func TestLegacyServerDriverWithManagerRoutes(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq", AccountID: "bot-1"})
	manager := platformio.NewManager()
	require.NoError(t, manager.RegisterDriver(context.Background(), driver))

	// 与 wiring.attachLegacyServer 相同的桥接：信封 → AcceptInbound。
	var mu sync.Mutex
	var handled []*datamodel.SessionMessage
	manager.SetInboundHandler(func(_ context.Context, msg *datamodel.SessionMessage) {
		mu.Lock()
		handled = append(handled, msg)
		mu.Unlock()
	})
	driver.OnEnvelope = func(ctx context.Context, envelope *platformio.InboundMessageEnvelope) {
		manager.AcceptInbound(ctx, envelope)
	}
	// 与 wiring 相同的连接建立补绑逻辑。
	driver.OnConnect = func(_, platform string) {
		if platform == "" {
			return
		}
		key := platformio.MustRouteKey(platform, "", "")
		manager.SendRoutes().Bind(platformio.RouteBinding{
			RouteKey: key, DriverID: driver.Descriptor().DriverID, DriverKind: platformio.DriverKindLegacy,
		})
	}

	// wx 平台的适配器连接（非默认平台，靠 OnConnect 补绑路由）。
	wx := driver.dialWithPlatform(t, "wx")
	waitForConns(t, driver, 1)
	// OnConnect 与连接登记几乎同时落地，这里等待补绑完成。
	driverID := driver.Descriptor().DriverID
	deadlineBind := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadlineBind) &&
		!manager.SendRoutes().HasBindingForDriver(platformio.MustRouteKey("wx", "", ""), driverID) {
		time.Sleep(5 * time.Millisecond)
	}
	require.True(t, manager.SendRoutes().HasBindingForDriver(
		platformio.MustRouteKey("wx", "", ""), driverID))

	incoming := decodeWxPrivatePayload(t)
	require.NoError(t, wx.conn.WriteMessage(websocket.TextMessage, incoming))

	// 入站：AcceptInbound 应分发一次，重复投递被去重。
	parsed, err := parseInboundPayload(incoming, "qq")
	require.NoError(t, err)
	require.Equal(t, "wx-1", parsed.MessageID)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		count := len(handled)
		mu.Unlock()
		if count >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	require.Len(t, handled, 1)
	require.Equal(t, "wx-1", handled[0].MessageID)
	mu.Unlock()

	require.NoError(t, wx.conn.WriteMessage(websocket.TextMessage, incoming))
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	require.Len(t, handled, 1, "重复入站消息必须被去重")
	mu.Unlock()

	// 出站：manager 用 session 解析器把 MD5 会话 ID 映射回 wx 平台。
	manager.SetSessionRouteResolver(func(string) (string, string, string) { return "wx", "bot-1", "" })
	sessionID, err := datamodel.CalculateSessionID("wx", "u9", "", "bot-1", "")
	require.NoError(t, err)

	got := make(chan string, 1)
	go func() {
		id, err := manager.SendOutbound(context.Background(), sessionID,
			[]datamodel.Component{&datamodel.TextComponent{Text: "管理器出站"}},
			platformio.OutboundOptions{})
		require.NoError(t, err)
		got <- id
	}()

	frame := wx.nextFrame(3 * time.Second)
	requestID := frame["request_id"].(string)
	payload := frame["payload"].(map[string]any)
	info := payload["message_info"].(map[string]any)
	require.Equal(t, "wx", info["platform"])
	wx.write(map[string]any{"request_id": requestID, "status": "ok", "actual_id": "wx-out-7"})
	require.Equal(t, "wx-out-7", <-got)

	// 回执被出站追踪器按外部 ID 记录。
	receipt, ok := manager.Tracker().GetReceiptByExternalID("wx-out-7")
	require.True(t, ok)
	require.Equal(t, platformio.DeliverySent, receipt.Status)
}

// decodeWxPrivatePayload 构造一条 wx 平台私聊入站报文。
func decodeWxPrivatePayload(t *testing.T) []byte {
	t.Helper()
	var frame map[string]any
	require.NoError(t, json.Unmarshal([]byte(testServerInboundPayload), &frame))
	info, _ := frame["message_info"].(map[string]any)
	info["platform"] = "wx"
	info["message_id"] = "wx-1"
	delete(info, "group_info")
	user, _ := info["user_info"].(map[string]any)
	user["user_id"] = "u9"
	return mustJSON(t, frame)
}

// TestLegacyServerDriverEchoHandler 验证 message_id_echo 自定义帧转交 OnEcho。
func TestLegacyServerDriverEchoHandler(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq"})

	echoed := make(chan map[string]any, 4)
	driver.OnEcho = func(_ context.Context, payload map[string]any) {
		echoed <- payload
	}

	adapter := driver.dial(t, "")
	waitForConns(t, driver, 1)
	adapter.write(map[string]any{
		"message_type_name": "message_id_echo",
		"is_custom_message": true,
		"content": map[string]any{
			"type":      "echo",
			"echo":      "wzai-1",
			"actual_id": "real-1",
		},
	})

	select {
	case payload := <-echoed:
		require.Equal(t, "wzai-1", payload["echo"])
		require.Equal(t, "real-1", payload["actual_id"])
	case <-time.After(3 * time.Second):
		t.Fatal("等待 message_id_echo 超时")
	}

	// 未注册的自定义类型被忽略，同一条连接后续入站仍正常。
	adapter.write(map[string]any{
		"message_type_name": "unknown_custom",
		"is_custom_message": true,
	})
	require.NoError(t, adapter.conn.WriteMessage(websocket.TextMessage, []byte(testServerInboundPayload)))
}

// TestLegacyServerDriverStopClosesConnections 验证 Stop 关闭全部连接且幂等。
func TestLegacyServerDriverStopClosesConnections(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq", Tokens: []string{"t"}})
	first := driver.dial(t, "t")
	second := driver.dial(t, "t")
	waitForConns(t, driver, 2)
	require.True(t, driver.Healthy())

	require.NoError(t, driver.Stop(context.Background()))
	require.NoError(t, driver.Stop(context.Background()))

	require.False(t, driver.Healthy())
	require.Equal(t, 0, driver.ConnectionCount())
	require.Empty(t, driver.Addr())

	// 两条适配器连接都应读到关闭错误。
	for _, adapter := range []*fakeAdapter{first, second} {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			adapter.mu.Lock()
			err := adapter.closeErr
			adapter.mu.Unlock()
			if err != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		adapter.mu.Lock()
		require.Error(t, adapter.closeErr)
		adapter.mu.Unlock()
	}

	// Stop 之后发送必须失败，而不是静默丢弃。
	_, err := driver.SendOutbound(context.Background(), "qq:bot-1", nil, platformio.OutboundOptions{})
	require.Error(t, err)
}

// TestLegacyServerDriverConnectionCallbacks 验证连接/断开回调与 ctx 取消。
func TestLegacyServerDriverConnectionCallbacks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	driver := NewLegacyServerDriver(LegacyServerConfig{
		Host: "127.0.0.1", Port: 0, Platform: "qq", Heartbeat: -1, ResponseTimeout: time.Second,
	})
	events := make(chan string, 8)
	driver.OnConnect = func(_, platform string) { events <- "connect:" + platform }
	driver.OnDisconnect = func(_, platform string) { events <- "disconnect:" + platform }

	require.NoError(t, driver.Start(ctx))
	require.NoError(t, driver.Start(ctx)) // 幂等

	adapter := driver.dial(t, "")
	waitForConns(t, driver, 1)
	select {
	case event := <-events:
		require.Equal(t, "connect:qq", event)
	case <-time.After(3 * time.Second):
		t.Fatal("等待连接回调超时")
	}

	// 适配器主动断开后服务端连接数归零。
	require.NoError(t, adapter.conn.Close())
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && driver.ConnectionCount() > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	require.Equal(t, 0, driver.ConnectionCount())
	select {
	case event := <-events:
		require.Equal(t, "disconnect:qq", event)
	case <-time.After(3 * time.Second):
		t.Fatal("等待断开回调超时")
	}

	// ctx 取消应让监听退出（对应 Python：服务随主事件循环取消而停止）。
	cancel()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && driver.Listening() {
		time.Sleep(10 * time.Millisecond)
	}
	require.False(t, driver.Listening())
	require.NoError(t, driver.Stop(context.Background()))
}

// waitForFramesDrained 排空适配器残余帧，避免 goroutine 泄漏到测试结束后。
func waitForFramesDrained(t *testing.T, adapter *fakeAdapter) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case _, ok := <-adapter.sent:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

// TestLegacyServerDriverHealthTracking 验证健康追踪：心跳时间随入站刷新，
// 断连后连接表清空。
func TestLegacyServerDriverHealthTracking(t *testing.T) {
	driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq"})
	adapter := driver.dial(t, "")
	waitForConns(t, driver, 1)

	health := driver.ConnectionHealth()
	require.Len(t, health, 1)
	for id, seen := range health {
		require.NotEmpty(t, id)
		require.WithinDuration(t, time.Now(), seen, 5*time.Second)
	}

	// 入站帧刷新最近活跃时间。
	before := time.Now()
	require.NoError(t, adapter.conn.WriteMessage(websocket.TextMessage, []byte(testServerInboundPayload)))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(driver.ConnectionHealth()) != 1 {
		time.Sleep(5 * time.Millisecond)
	}
	for _, seen := range driver.ConnectionHealth() {
		require.False(t, seen.Before(before.Add(-time.Second)))
	}

	// 断连后连接表与健康表同时清空。
	require.NoError(t, adapter.conn.Close())
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(driver.ConnectionHealth()) > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	require.Empty(t, driver.ConnectionHealth())
	require.False(t, driver.Healthy())
}

// TestServerTokenFromRequest 覆盖 token 提取的三种来源。
func TestServerTokenFromRequest(t *testing.T) {
	req := httptest.NewRequest("GET", "/ws?token=abc", nil)
	require.Equal(t, "abc", serverTokenFromRequest(req))

	req = httptest.NewRequest("GET", "/ws", nil)
	req.Header.Set("Authorization", "Bearer abc")
	require.Equal(t, "abc", serverTokenFromRequest(req))

	req = httptest.NewRequest("GET", "/ws", nil)
	req.Header.Set("Sec-WebSocket-Protocol", "abc")
	require.Equal(t, "abc", serverTokenFromRequest(req))

	req = httptest.NewRequest("GET", "/ws", nil)
	require.Empty(t, serverTokenFromRequest(req))
}

// TestServerFrameHelpers 覆盖回执帧识别与状态判定。
func TestServerFrameHelpers(t *testing.T) {
	decode := func(raw string) map[string]any {
		var frame map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &frame))
		return frame
	}

	// 标准入站报文不能被误判为回执。
	id, response := parseServerResponseFrame(decode(testServerInboundPayload))
	require.Empty(t, id)
	require.Nil(t, response)

	// 三种回执形态。
	id, response = parseServerResponseFrame(decode(`{"request_id":"r1","status":"ok","actual_id":"a1"}`))
	require.Equal(t, "r1", id)
	require.NotNil(t, response)
	require.True(t, response.ok)
	require.Equal(t, "a1", response.actualID)

	id, response = parseServerResponseFrame(decode(`{"content":{"echo":"r2","actual_id":"a2","type":"echo"}}`))
	require.Equal(t, "r2", id)
	require.Equal(t, "a2", response.actualID)

	id, response = parseServerResponseFrame(decode(`{"message_id":"r3","success":false,"error":"boom"}`))
	require.Equal(t, "r3", id)
	require.False(t, response.ok)
	require.Equal(t, "boom", response.err)

	// 只有裸 message_id（无状态字段）不足以判定为回执。
	id, response = parseServerResponseFrame(decode(`{"message_id":"r4"}`))
	require.Empty(t, id)
	require.Nil(t, response)

	// 缺省状态视为成功；code 非 0 视为失败。
	require.True(t, serverFrameOK(decode(`{"request_id":"r","data":{}}`)))
	require.False(t, serverFrameOK(decode(`{"request_id":"r","code":400,"data":{}}`)))
	require.False(t, serverFrameOK(decode(`{"request_id":"r","status":"SENT_FAILED"}`)))
	require.True(t, serverFrameOK(decode(`{"request_id":"r","status":"Sent"}`)))

	// 自定义类型名识别。
	require.Equal(t, "message_id_echo", serverCustomTypeName(decode(
		`{"is_custom_message":true,"message_type_name":"message_id_echo"}`)))
	require.Equal(t, "message_id_echo", serverCustomTypeName(decode(
		`{"type":"custom_message_id_echo"}`)))
	require.Empty(t, serverCustomTypeName(decode(testServerInboundPayload)))
}
