// 本文件实现 LegacyServerDriver：以 WebSocket **服务端**模式托管 maim_message
// 消息入口，让外部适配器反向连接 Bot。
//
// 对应 Python：
//   - src/common/message_server/server.py / api.py —— MessageServer 把 /ws 路由
//     挂载到全局 FastAPI 应用，再由 uvicorn 监听 maim_message.ws_server_host:
//     ws_server_port（api.py:32-47 的 enable_token / add_valid_token）；
//   - maim_message 包 WebSocketServer —— token 鉴权、平台连接表
//     （platform_websockets[platform]）、send_message 按平台回写；
//   - src/chat/message_receive/uni_message_sender.py —— 出站经
//     MessageServer.send_message(message_base) 投递给适配器；
//   - src/main.py MainSystem._register_message_handlers —— 入站交给
//     chat_bot.message_process，message_id_echo 交给 chat_bot.echo_message_process。
//
// 方向说明：legacy.go 的 LegacyDriver 是 Bot 主动拨号到适配器（客户端模式），
// 与 Python 实际形态相反 —— Python 版 Bot 才是被连接的一方。本文件补齐服务端模式，
// 不修改 LegacyDriver。
package drivers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/platformio"
)

// 默认参数（与 maim_message 0.6.6 的 WebSocketServer / message_server 对齐）。
const (
	// DefaultServerPath 是适配器连接的 WS 路径（MessageServer 默认 path="/ws"）。
	DefaultServerPath = "/ws"
	// DefaultServerResponseTimeout 是等待适配器回执的超时时间。
	DefaultServerResponseTimeout = 10 * time.Second
	// DefaultServerHeartbeat 是服务端 PING 间隔（uvicorn ws_ping_interval=30）。
	DefaultServerHeartbeat = 30 * time.Second
	// DefaultServerWriteTimeout 是单帧写超时。
	DefaultServerWriteTimeout = 10 * time.Second
	// maxServerMessageSize 对应 maim_message 的 max_message_size=104_857_600。
	maxServerMessageSize = 104_857_600
	// serverStopDrainTimeout 对应 message_server.Server.shutdown 的 3 秒超时。
	serverStopDrainTimeout = 3 * time.Second
)

// 服务端模式的错误定义。
var (
	// ErrServerNotRunning 表示驱动尚未 Start。
	ErrServerNotRunning = errors.New("适配器服务端未启动")
	// ErrNoAdapterConnection 表示当前没有任何已鉴权的适配器连接。
	ErrNoAdapterConnection = errors.New("没有可用的适配器连接")
	// ErrResponseTimeout 表示等待适配器回执超时。
	ErrResponseTimeout = errors.New("等待适配器回执超时")
	// ErrAdapterRejected 表示适配器显式回报发送失败。
	ErrAdapterRejected = errors.New("适配器拒绝发送")
)

// driverDeliveryError 把驱动层的错误包成**结构化的投递结果**
// （contracts.DeliveryError），让上层不必靠中文错误文本去猜
// "这次到底送没送到"。
//
// 为什么必须由驱动层来分类：驱动层**知道**每种失败的确切语义
// （回执超时 = 平台可能已经收下；适配器显式拒绝 = 确定没送到），
// 而这些语义在错误文本里是**中文**的 —— 共享分类器的英文正则压根匹配不上
// （"适配器拒绝发送" vs "adapter rejected"）。靠文本猜 ⇒ 明明是确定失败
// 却被判成"结果未知" ⇒ **不重发 ⇒ 回复静默丢失**。
//
// 判定口径（Hermes）：
//   - **确定没送到**（failed_definite）：请求根本没发出去（服务端没起、
//     没有连接、写入失败）⇒ 换绑定重发是安全的；
//   - **可能已送到**（failed_ambiguous）：请求发出去了但**回执没回来**
//     （超时 / 被取消 / 连接中断）⇒ 平台可能已经显示 ⇒ **禁止重发**；
//   - **适配器显式拒绝**（failed_definite）：适配器明确回报失败
//     ⇒ 确定没送到（但重试通常也没用，除非它是限流）。
//
// retryable 表示"这个错误本身是不是瞬时的"（与 Kind **正交**）：
// 限流/5xx 瞬时（true），鉴权/请求非法永久（false）。
func driverDeliveryError(outcome contracts.DeliveryOutcome, cause error) error {
	if outcome.Reason == "" && cause != nil {
		outcome.Reason = contracts.RedactSensitive(cause.Error())
	}
	var inner error
	if cause != nil {
		inner = &driverRedactedError{
			msg:   contracts.RedactSensitive(cause.Error()),
			cause: cause,
		}
	}
	return &contracts.DeliveryError{Outcome: outcome, Err: inner}
}

// driverRedactedError 是**对外文本已脱敏**、但保留原始错误链的错误。
type driverRedactedError struct {
	msg   string
	cause error
}

// Error 返回脱敏后的错误文本。
func (e *driverRedactedError) Error() string { return e.msg }

// Unwrap 返回原始错误，保留错误链。
func (e *driverRedactedError) Unwrap() error { return e.cause }

// driverOutcomeNotSent 构造"确定没送到"的投递结果。
//
// retryable 决定"值不值得重试"（限流 true、鉴权 false）。
func driverOutcomeNotSent(reason string, retryable bool) contracts.DeliveryOutcome {
	return contracts.DeliveryOutcome{
		Kind:      contracts.DeliveryFailedDefinite,
		Reason:    reason,
		Retryable: retryable,
	}
}

// driverOutcomeMayHaveSent 构造"可能已送到"的投递结果。
//
// ⚠️ 这类结果**一律禁止重发**（CanResend() 要求 Kind==failed_definite）。
func driverOutcomeMayHaveSent(reason string, retryable bool) contracts.DeliveryOutcome {
	return contracts.DeliveryOutcome{
		Kind:      contracts.DeliveryFailedAmbiguous,
		Reason:    reason,
		Retryable: retryable,
	}
}

// driverStatusCodeRE 匹配适配器错误文本里的 HTTP 状态码。
//
// 只认 100~599 的合法状态码，且数字要独立成词（避免把消息 ID 误判成状态码）。
var driverStatusCodeRE = regexp.MustCompile(`(?i)(?:status(?:_code)?\s*[:=]\s*|code\s*[:=]\s*)?\b([1-5][0-9]{2})\b`)

// extractDriverStatusCode 从适配器错误文本里抠出 HTTP 状态码。
//
// 适配器的错误文本形如 "429 too many requests" / "status_code=401" /
// "send failed (503)" —— 状态码是判断"值不值得重试"最可靠的信号
// （比中文文本可靠得多）。
func extractDriverStatusCode(text string) (int, bool) {
	matches := driverStatusCodeRE.FindStringSubmatch(text)
	if len(matches) < 2 {
		return 0, false
	}
	code, err := strconv.Atoi(matches[1])
	if err != nil || code < 100 || code > 599 {
		return 0, false
	}
	return code, true
}

// LegacyServerConfig 是 LegacyServerDriver 的监听配置。
//
// 前三项与 bot_config.toml 的 [maim_message] 对应（internal/config
// MaimMessageConfig：ws_server_host / ws_server_port / auth_token）。
type LegacyServerConfig struct {
	// Host 是监听地址（Python 默认 0.0.0.0）。
	Host string
	// Port 是监听端口（Python 默认 8000）；0 表示随机端口（测试用）。
	Port int
	// Path 是 WS 路径，空时使用 DefaultServerPath。
	Path string
	// Tokens 是允许接入的鉴权 token（对应 auth_token 列表 + add_valid_token）。
	// 非空时启用鉴权：适配器必须以 ?token= 查询参数或 Authorization 头携带有效值
	//（Python 0.6.6 旧链用 Authorization 头，本实现两者皆接受，规格优先 ?token=）。
	Tokens []string
	// Platform 是该驱动所属平台名（连接未声明 platform 时的兜底值）。
	Platform string
	// AccountID 是机器人账号 ID（self_id），参与路由键。
	AccountID string
	// ResponseTimeout 是等待适配器回执的超时时间，默认 10s。
	ResponseTimeout time.Duration
	// Heartbeat 是服务端 PING 间隔；显式传负值关闭心跳（测试用），零取默认 30s。
	Heartbeat time.Duration
	// WriteTimeout 是单帧写超时，默认 10s。
	WriteTimeout time.Duration
}

// 编译期确认服务端驱动实现 platformio.Driver 接口。
var _ platformio.Driver = (*LegacyServerDriver)(nil)

// serverTarget 是出站回写所需的目标信息（按 session_id 缓存）。
//
// 对应 Python：SessionMessage.to_maim_message 里 receiver_info / group_info /
// user_info 的推导（Go 版 platformio 只有 session_id，MD5 摘要不可逆，
// 因此由服务端驱动记住“这条会话上次是从哪个路由键进来的”）。
type serverTarget struct {
	routeKey  platformio.RouteKey
	groupID   string
	groupName string
	userID    string
	userNick  string
	seenAt    time.Time
}

// targetCache 是有界 FIFO 缓存（避免会话过多时无界增长）。
type targetCache struct {
	mu      sync.Mutex
	items   map[string]*serverTarget
	order   []string
	maxSize int
}

func newTargetCache(maxSize int) *targetCache {
	if maxSize <= 0 {
		maxSize = 4096
	}
	return &targetCache{items: map[string]*serverTarget{}, maxSize: maxSize}
}

// store 记录/更新一条会话目标。
func (c *targetCache) store(sessionID string, target *serverTarget) {
	if sessionID == "" || target == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.items[sessionID]; !exists {
		c.order = append(c.order, sessionID)
	}
	c.items[sessionID] = target
	for len(c.order) > c.maxSize {
		evicted := c.order[0]
		c.order = c.order[1:]
		delete(c.items, evicted)
	}
}

// get 读取一条会话目标。
func (c *targetCache) get(sessionID string) (*serverTarget, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	target, ok := c.items[sessionID]
	return target, ok
}

// Len 返回缓存条目数（测试与观测用）。
func (c *targetCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// serverConnection 是一条已鉴权的适配器连接。
//
// 对应 Python：WebSocketServer.active_websockets / platform_websockets 的成员。
type serverConnection struct {
	// id 是连接标识（对应 maim_message 的 connection uuid）。
	id string
	// platform 是连接上报的平台名（header 或 query 的 platform）。
	platform string
	// conn 是底层 websocket 连接。
	conn *wsConn
	// remote 是对端地址（日志用）。
	remote string
	// lastPong 记录最近一次收到 pong / 任意入站帧的时间（健康追踪）。
	lastPong atomic.Pointer[time.Time]
	// closed 标记连接已进入关闭流程。
	closed atomic.Bool
}

// pendingRequest 是一次等待适配器回执的出站请求。
//
// 通道容量为 1 且永不关闭：回执 / 失败只会投递一次（settled 保护），
// 这样超时、连接断开与迟到回执之间不存在“向已关闭通道发送”的竞争。
type pendingRequest struct {
	mu      sync.Mutex
	conn    *serverConnection
	ch      chan *serverResponseFrame
	settled bool
}

// deliver 投递一个终态结果，返回是否为首次投递。
func (p *pendingRequest) deliver(frame *serverResponseFrame) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.settled {
		return false
	}
	p.settled = true
	p.ch <- frame
	return true
}

// fail 以“连接不可用”终态结束等待（连接断开、服务停止等）。
func (p *pendingRequest) fail(reason string) bool {
	return p.deliver(&serverResponseFrame{ok: false, dropped: true, err: reason})
}

// failWith 以指定终态结束等待（超时 / 取消等专属错误）。
func (p *pendingRequest) failWith(frame *serverResponseFrame) bool {
	return p.deliver(frame)
}

// serverResponseFrame 是适配器回执帧的解析结果。
type serverResponseFrame struct {
	// ok 表示适配器是否成功发送。
	ok bool
	// actualID 是平台侧真实消息 ID（message_id_echo 的 actual_id）。
	actualID string
	// err 是适配器回报的错误信息。
	err string
	// timeout / cancelled / dropped 标记本地终态（不是适配器应答），
	// 便于上层返回专属错误。
	timeout   bool
	cancelled bool
	dropped   bool
	// raw 是原始帧字典，便于上层记录。
	raw map[string]any
}

// LegacyServerDriver 以 WebSocket 服务端模式接收外部适配器连接。
//
// 对应 Python：maim_message.MessageServer（由 src/common/message_server/api.py
// 构造）+ WebSocketServer。行为对齐：
//   - 多条适配器连接共存，按 platform 归类（platform_websockets）；
//   - 入站 JSON → parseInboundPayload（wire.go）→ OnEnvelope / OnMessage；
//   - 自定义消息 message_id_echo → OnEcho（对应 echo_message_process）；
//   - 出站动作帧 → round-robin 选中一条活动连接 → 等待同 id 回执（超时可配）；
//   - Healthy() = 正在监听且至少有一条活动连接。
type LegacyServerDriver struct {
	cfg  LegacyServerConfig
	log  *logger.Logger
	desc platformio.DriverDescriptor

	mu      sync.RWMutex
	healthy bool
	addr    string
	server  *http.Server
	conns   map[string]*serverConnection
	order   []string // 连接注册顺序，供 round-robin 使用
	next    int      // 最近一次使用的连接下标
	tokens  map[string]struct{}
	pending map[string]*pendingRequest
	targets *targetCache

	runCtx context.Context
	cancel context.CancelFunc
	// serveDone 是 Serve 协程的退出信号（在 Start 里创建，避免 WaitGroup
	// 在 Wait 与 Add 之间竞争）。
	serveDone chan struct{}
	// activeWorkers 统计活动读循环 + 心跳协程数量，Stop 据此等待退出。
	activeWorkers atomic.Int64
	requestSeq    atomic.Uint64 // 出站请求序号

	// OnEnvelope 是入站信封回调（app 层桥接到 platformio.Manager.AcceptInbound）。
	OnEnvelope func(ctx context.Context, envelope *platformio.InboundMessageEnvelope)
	// OnMessage 是入站会话消息回调（platformio.InboundHandler 同签名）。
	OnMessage func(ctx context.Context, msg *datamodel.SessionMessage)
	// OnEcho 处理 message_id_echo（对应 chat_bot.echo_message_process）。
	OnEcho func(ctx context.Context, payload map[string]any)
	// OnConnect / OnDisconnect 在适配器接入 / 断开时回调。
	OnConnect    func(id, platform string)
	OnDisconnect func(id, platform string)
	// PlatformResolver 由应用层注入：从 session_id 反推平台名
	//（session_id 是 MD5 摘要不可逆）。未注入时用 cfg.Platform。
	PlatformResolver func(sessionID string) string
}

// NewLegacyServerDriver 创建服务端模式驱动（不立即监听）。
func NewLegacyServerDriver(cfg LegacyServerConfig) *LegacyServerDriver {
	if cfg.Path == "" {
		cfg.Path = DefaultServerPath
	}
	if cfg.ResponseTimeout <= 0 {
		cfg.ResponseTimeout = DefaultServerResponseTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = DefaultServerWriteTimeout
	}
	if cfg.Heartbeat == 0 {
		cfg.Heartbeat = DefaultServerHeartbeat
	}
	tokens := map[string]struct{}{}
	for _, token := range cfg.Tokens {
		if trimmed := strings.TrimSpace(token); trimmed != "" {
			tokens[trimmed] = struct{}{}
		}
	}
	// DriverID 保留调用方原始写法（与 LegacyDriver 的 "legacy:%s" 一致），
	// 平台名由 MustRouteKeyDesc 统一转小写。
	accountID := cfg.AccountID
	scope := ""
	desc := platformio.MustRouteKeyDesc(cfg.Platform, &accountID, &scope,
		platformio.DriverKindLegacy, fmt.Sprintf("legacy_server:%s", cfg.Platform))
	if desc.Metadata == nil {
		desc.Metadata = map[string]any{}
	}
	desc.Metadata["path"] = cfg.Path

	return &LegacyServerDriver{
		cfg:     cfg,
		log:     logger.Get("legacy_server_driver"),
		desc:    desc,
		conns:   map[string]*serverConnection{},
		pending: map[string]*pendingRequest{},
		targets: newTargetCache(4096),
		tokens:  tokens,
	}
}

// Descriptor 返回驱动描述（kind=legacy，与客户端驱动共用路由语义）。
//
// 平台名取自 cfg.Platform：应用层（wiring.attachLegacyServer）在
// bot.platform 为空时直接拒绝启动服务端，因为 platform 是路由键的必要维度。
func (d *LegacyServerDriver) Descriptor() platformio.DriverDescriptor { return d.desc }

// Healthy 返回服务端是否在监听且至少有一条活动连接。
//
// 对应 Python：WebSocketServer.send_message 在无平台连接时返回 False。
func (d *LegacyServerDriver) Healthy() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.healthy && len(d.conns) > 0
}

// Listening 返回监听是否已建立。
func (d *LegacyServerDriver) Listening() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.healthy
}

// Addr 返回实际监听地址（Port=0 时用于取随机端口）。
func (d *LegacyServerDriver) Addr() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.addr
}

// ConnectionCount 返回当前活动连接数。
func (d *LegacyServerDriver) ConnectionCount() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.conns)
}

// ConnectionHealth 返回每条连接的“最近活跃时间”（连接 id → 时间），
// 用于观测适配器是否还在心跳（对应 Python 侧 uvicorn 的 ping 超时判定）。
func (d *LegacyServerDriver) ConnectionHealth() map[string]time.Time {
	d.mu.RLock()
	conns := make([]*serverConnection, 0, len(d.conns))
	for _, conn := range d.conns {
		conns = append(conns, conn)
	}
	d.mu.RUnlock()

	out := make(map[string]time.Time, len(conns))
	for _, conn := range conns {
		if last := conn.lastPong.Load(); last != nil {
			out[conn.id] = *last
		}
	}
	return out
}

// PendingCount 返回等待回执的出站请求数量。
func (d *LegacyServerDriver) PendingCount() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.pending)
}

// AddToken 追加一个有效 token（对应 MessageServer.add_valid_token）。
func (d *LegacyServerDriver) AddToken(token string) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return
	}
	d.mu.Lock()
	d.tokens[trimmed] = struct{}{}
	d.mu.Unlock()
}

// RemoveToken 移除一个 token（对应 remove_valid_token）。
func (d *LegacyServerDriver) RemoveToken(token string) {
	d.mu.Lock()
	delete(d.tokens, strings.TrimSpace(token))
	d.mu.Unlock()
}

// ValidateToken 判断 token 是否有效；未配置任何 token 时全部放行
// （对应 maim_message verify_token：enable_token=False 时恒真）。
func (d *LegacyServerDriver) ValidateToken(token string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.tokens) == 0 {
		return true
	}
	_, ok := d.tokens[token]
	return ok
}

// serverConnectionID 为每条连接生成短随机标识（对应 maim_message 的 uuid）。
func serverConnectionID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("conn-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// ptrTime 返回时间指针。
func ptrTime(value time.Time) *time.Time { return &value }

// serverTokenFromRequest 提取鉴权信息：?token= 优先，其次 Authorization /
// Sec-WebSocket-Protocol 头（对应 0.6.6 用 Authorization 的形态）。
func serverTokenFromRequest(r *http.Request) string {
	if token := strings.TrimSpace(r.URL.Query().Get("token")); token != "" {
		return token
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		return strings.TrimPrefix(strings.TrimPrefix(auth, "Bearer "), "bearer ")
	}
	return strings.TrimSpace(r.Header.Get("Sec-WebSocket-Protocol"))
}

// Start 建立监听并进入服务循环（非阻塞，服务在协程内运行）。
//
// 对应 Python：MessageServer.run() → WebSocketServer.start() → uvicorn.serve()。
// 重复调用是幂等的（platformio.Driver 约定）。
func (d *LegacyServerDriver) Start(ctx context.Context) error {
	d.mu.Lock()
	if d.cancel != nil {
		d.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	d.runCtx = runCtx
	d.cancel = cancel
	d.mu.Unlock()

	host := d.cfg.Host
	if host == "" {
		host = "127.0.0.1"
	}
	addr := net.JoinHostPort(host, strconv.Itoa(d.cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		cancel()
		d.mu.Lock()
		d.cancel = nil
		d.runCtx = nil
		d.mu.Unlock()
		return fmt.Errorf("适配器服务端监听 %s 失败: %w", addr, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc(d.cfg.Path, d.handleWebSocket)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}

	serveDone := make(chan struct{})
	d.mu.Lock()
	d.server = httpSrv
	d.serveDone = serveDone
	d.addr = ln.Addr().String()
	d.healthy = true
	d.mu.Unlock()

	go func() {
		defer close(serveDone)
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			d.log.Errorf("适配器服务端异常退出: %v", err)
		}
	}()

	// 上下文取消时自动关停（长生命周期协程必须可被 context 取消）。
	// 看护协程本身不在 d.wg 内，可安全调用 shutdown 等待其余协程退出。
	go func() {
		<-runCtx.Done()
		_ = d.shutdown()
	}()

	d.log.Infof("适配器服务端已监听 %s%s (platform=%s, tokens=%d)",
		d.Addr(), d.cfg.Path, d.cfg.Platform, len(d.tokens))
	return nil
}

// Stop 关停监听、关闭全部连接并等待读循环退出。
//
// 对应 Python：MessageServer.stop()：running=False → 逐个
// websocket.close(1000, "服务器关闭") → uvicorn shutdown（3 秒超时）。
// 重复调用幂等。
func (d *LegacyServerDriver) Stop(_ context.Context) error {
	return d.shutdown()
}

// shutdown 执行一次完整关停（并发/重复调用安全）。
//
// 上下文取消路径（Start 内的看护协程）也走这里，保证取消后
// Listening()/Healthy() 立即转为 false，与 Python 服务随主循环退出一致。
// 各步骤本身都是幂等的，因此并发进入时最多重复一次等待，不会互相破坏。
func (d *LegacyServerDriver) shutdown() error {
	d.mu.Lock()
	cancel := d.cancel
	d.cancel = nil
	d.runCtx = nil
	d.healthy = false
	d.addr = ""
	conns := make([]*serverConnection, 0, len(d.conns))
	for _, conn := range d.conns {
		conns = append(conns, conn)
	}
	d.conns = map[string]*serverConnection{}
	d.order = nil
	pending := d.pending
	d.pending = map[string]*pendingRequest{}
	d.mu.Unlock()

	// 顺序对齐 Python MessageServer.stop()：
	//   1) running=False（上面已置）；
	//   2) 逐个 websocket.close(1000, "服务器关闭") —— 先发正常关闭帧，
	//      避免直接 srv.Close() 把连接粗暴掐断让适配器看到异常断开；
	//   3) 让未决回执失败；
	//   4) 取消上下文并关闭监听。
	for _, conn := range conns {
		d.closeConnection(conn, websocket.CloseNormalClosure, "服务端关闭")
	}
	for _, request := range pending {
		request.fail("适配器服务端已停止")
	}
	if cancel != nil {
		cancel()
	}
	d.closeServer()

	// 等待后台协程退出。这里用计数 + 通道轮询而不是 sync.WaitGroup：
	// WaitGroup 在 Wait 与并发 Add 之间属于误用，而新连接随时可能在
	// 上一毫秒刚把自己登记进来。
	deadline := time.Now().Add(serverStopDrainTimeout)
	var waitErr error
	for {
		if d.activeWorkers.Load() <= 0 && d.serveClosed() {
			break
		}
		if !time.Now().Before(deadline) {
			waitErr = fmt.Errorf("适配器服务端关停超时（%s），仍有 %d 个后台协程未退出",
				serverStopDrainTimeout, d.activeWorkers.Load())
			d.log.Warn(waitErr)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return waitErr
}

// serveClosed 返回 Serve 协程是否已退出。
func (d *LegacyServerDriver) serveClosed() bool {
	d.mu.RLock()
	done := d.serveDone
	d.mu.RUnlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// closeServer 关闭底层 HTTP 服务（幂等）。
//
// 对应 Python：uvicorn Server.should_exit / force_exit + shutdown(timeout=3)。
func (d *LegacyServerDriver) closeServer() {
	d.mu.Lock()
	srv := d.server
	d.server = nil
	d.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

// handleWebSocket 升级连接、鉴权并进入读循环。
//
// 对应 Python：WebSocketServer._setup_routes 内的 websocket_endpoint：
// 鉴权失败 → close(code=1008, reason="无效的令牌")；这里在 HTTP 握手阶段
// 直接回 401（未升级前拒绝比升级后立即关闭更干净，规格要求 401）。
func (d *LegacyServerDriver) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	token := serverTokenFromRequest(r)
	if !d.ValidateToken(token) {
		d.log.Warnf("拒绝适配器连接：token 无效 (remote=%s)", r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !d.Listening() {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	upgrader := websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		// 面板与适配器可能跨源部署，Python 侧 uvicorn 亦不做同源校验。
		CheckOrigin: func(*http.Request) bool { return true },
	}
	raw, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		d.log.Warnf("WebSocket 握手失败: %v", err)
		return
	}

	platform := strings.TrimSpace(r.Header.Get("platform"))
	if platform == "" {
		platform = strings.TrimSpace(r.URL.Query().Get("platform"))
	}
	if platform == "" {
		platform = strings.ToLower(strings.TrimSpace(d.cfg.Platform))
	}

	conn := &serverConnection{
		id:       serverConnectionID(),
		platform: platform,
		conn:     newWSConn(raw),
		remote:   r.RemoteAddr,
	}
	conn.lastPong.Store(ptrTime(time.Now()))
	// 在登记连接之前先计入后台协程数，确保并发的 Stop 一定能等到本连接退出。
	d.activeWorkers.Add(1)
	defer d.activeWorkers.Add(-1)

	d.registerConnection(conn)
	defer func() {
		d.unregisterConnection(conn)
	}()

	stopHeartbeat := d.startHeartbeat(conn)
	defer stopHeartbeat()

	d.readLoop(conn)
}

// registerConnection 记录一条新连接。
//
// 对应 Python：active_websockets.add + platform_websockets[platform]=ws。
// Python 版遇到同平台重复连接会关闭旧连接；这里保留多路连接（round-robin
// 投递更健壮），仅记录告警，行为差异在注释中说明。
func (d *LegacyServerDriver) registerConnection(conn *serverConnection) {
	d.mu.Lock()
	samePlatform := 0
	for _, existing := range d.conns {
		if existing.platform == conn.platform {
			samePlatform++
		}
	}
	d.conns[conn.id] = conn
	d.order = append(d.order, conn.id)
	d.mu.Unlock()

	if samePlatform > 0 {
		d.log.Warnf("平台 %s 已存在 %d 条适配器连接，新连接将参与 round-robin: id=%s",
			conn.platform, samePlatform, conn.id)
	}
	d.log.Infof("适配器已连接: id=%s platform=%s remote=%s", conn.id, conn.platform, conn.remote)
	if d.OnConnect != nil {
		d.OnConnect(conn.id, conn.platform)
	}
}

// unregisterConnection 摘除连接并让其未决回执立即失败。
func (d *LegacyServerDriver) unregisterConnection(conn *serverConnection) {
	d.mu.Lock()
	if existing, ok := d.conns[conn.id]; ok && existing == conn {
		delete(d.conns, conn.id)
		for i, id := range d.order {
			if id == conn.id {
				d.order = append(d.order[:i], d.order[i+1:]...)
				break
			}
		}
	}
	// 摘除属于该连接的未决请求（调用方已持锁，逐个 fail 需在解锁后执行）。
	orphaned := make([]*pendingRequest, 0)
	orphanIDs := make([]string, 0)
	for requestID, request := range d.pending {
		if request.conn == conn {
			orphaned = append(orphaned, request)
			orphanIDs = append(orphanIDs, requestID)
		}
	}
	for _, requestID := range orphanIDs {
		delete(d.pending, requestID)
	}
	d.mu.Unlock()

	for _, request := range orphaned {
		request.fail(fmt.Sprintf("适配器连接 %s 已断开", conn.id))
	}

	d.log.Infof("适配器已断开: id=%s platform=%s", conn.id, conn.platform)
	if d.OnDisconnect != nil {
		d.OnDisconnect(conn.id, conn.platform)
	}
}

// closeConnection 发送关闭帧并断开底层连接（幂等）。
func (d *LegacyServerDriver) closeConnection(conn *serverConnection, code int, reason string) {
	if !conn.closed.CompareAndSwap(false, true) {
		return
	}
	deadline := time.Now().Add(time.Second)
	_ = conn.conn.conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(code, reason), deadline)
	conn.conn.Close()
}

// startHeartbeat 周期发送 PING（对应 uvicorn ws_ping_interval=30 /
// ws_ping_timeout=10），并跟踪 pong 时间用于健康判定。返回停止函数。
func (d *LegacyServerDriver) startHeartbeat(conn *serverConnection) func() {
	conn.conn.conn.SetPongHandler(func(string) error {
		conn.lastPong.Store(ptrTime(time.Now()))
		return nil
	})
	// 收到任意入站文本帧也视为活跃（Python 侧不区分）。
	conn.conn.conn.SetPingHandler(func(appData string) error {
		conn.lastPong.Store(ptrTime(time.Now()))
		return conn.conn.conn.WriteControl(websocket.PongMessage, []byte(appData),
			time.Now().Add(d.cfg.WriteTimeout))
	})
	if d.cfg.Heartbeat < 0 {
		return func() {}
	}

	runCtx := d.runContext()
	if runCtx == nil {
		return func() {}
	}
	stopCtx, cancel := context.WithCancel(runCtx)
	d.activeWorkers.Add(1)
	go func() {
		defer d.activeWorkers.Add(-1)
		ticker := time.NewTicker(d.cfg.Heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-stopCtx.Done():
				return
			case <-ticker.C:
				if conn.closed.Load() {
					return
				}
				if err := conn.conn.conn.WriteControl(websocket.PingMessage, nil,
					time.Now().Add(d.cfg.WriteTimeout)); err != nil {
					d.log.Debugf("适配器 %s 心跳失败: %v", conn.id, err)
					d.closeConnection(conn, websocket.CloseGoingAway, "心跳失败")
					return
				}
			}
		}
	}()
	return cancel
}

// runContext 返回驱动运行上下文（可能为 nil，表示未启动）。
func (d *LegacyServerDriver) runContext() context.Context {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.runCtx
}

// readLoop 读取适配器帧并分发，直到连接关闭或上下文取消。
//
// 对应 Python：websocket_endpoint 的 receive_json 循环 + process_message。
// readLoop 读取适配器帧并分发，直到连接关闭或上下文取消。
//
// 对应 Python：websocket_endpoint 的 receive_json 循环 + process_message。
// 后台协程计数由 handleWebSocket 统一负责（同一条连接只计一次）。
func (d *LegacyServerDriver) readLoop(conn *serverConnection) {

	runCtx := d.runContext()
	if runCtx == nil {
		return
	}
	watchdog := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			conn.conn.Close()
		case <-watchdog:
		}
	}()
	defer close(watchdog)

	conn.conn.conn.SetReadLimit(maxServerMessageSize)
	for {
		_, data, err := conn.conn.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err,
				websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				d.log.Warnf("适配器 %s 读取失败: %v", conn.id, err)
			} else {
				d.log.Debugf("适配器 %s 连接关闭: %v", conn.id, err)
			}
			d.closeConnection(conn, websocket.CloseNormalClosure, "")
			return
		}
		conn.lastPong.Store(ptrTime(time.Now()))
		d.handleFrame(conn, data)
	}
}

// handleFrame 解析并分发一条适配器帧。
//
// 对应 Python：BaseMessageHandler.process_message（maim_message/api.py）：
//   - is_custom_message / message_type_name 命中已注册的自定义处理器 → 自定义分支；
//   - 其余进入全局 message_handlers（chat_bot.message_process）。
//
// Go 版分支规则：
//   - 带 request_id / message_id（或 content.echo）且带 status/ok 的帧 → 出站回执；
//   - type == "sys_std" 或带 message_info 的帧 → 标准入站消息；
//   - message_type_name == "message_id_echo"（或 type == "custom_message_id_echo"）
//     → OnEcho；
//   - 其余未知类型只记调试日志。
//
// handleFrame 解析并分发一条适配器帧。
//
// 对应 Python：BaseMessageHandler.process_message（maim_message/api.py）：
//   - is_custom_message / message_type_name 命中已注册的自定义处理器 → 自定义分支；
//   - 其余进入全局 message_handlers（chat_bot.message_process）。
//
// Go 版分支规则（顺序与 Python 一致，自定义优先）：
//   - message_type_name == "message_id_echo"（或 type == "custom_..."）→ OnEcho；
//   - 带 request_id / message_id（或 content.echo）且带状态字段的帧 → 出站回执；
//   - type == "sys_std" 或带 message_info 的帧 → 标准入站消息；
//   - 其余未知类型只记调试日志。
func (d *LegacyServerDriver) handleFrame(conn *serverConnection, data []byte) {
	var frame map[string]any
	if err := json.Unmarshal(data, &frame); err != nil {
		d.log.Warnf("解析适配器帧失败: %v", err)
		return
	}

	// 1. 自定义消息（message_id_echo 等）优先，与 Python 判定顺序一致。
	if name := serverCustomTypeName(frame); name != "" {
		switch name {
		case "message_id_echo":
			payload, _ := frame["content"].(map[string]any)
			if payload == nil {
				payload, _ = frame["payload"].(map[string]any)
			}
			if payload == nil {
				payload = frame
			}
			d.log.Debugf("收到 message_id_echo: %s", conn.id)
			if d.OnEcho != nil {
				d.OnEcho(d.handlerContext(), payload)
			}
			return
		default:
			d.log.Debugf("收到未注册的自定义消息类型 %s，已忽略", name)
			return
		}
	}

	// 2. 出站回执：能匹配到请求 ID 且带状态特征时按回执处理。
	if requestID, response := parseServerResponseFrame(frame); response != nil {
		d.resolveResponse(requestID, response)
		return
	}

	// 3. 标准入站消息（type == "sys_std" 时载荷在 payload 字段里）。
	payloadBytes := data
	if typed, _ := frame["type"].(string); typed == "sys_std" {
		nested, ok := frame["payload"]
		if !ok {
			d.log.Warnf("sys_std 帧缺少 payload，已丢弃")
			return
		}
		encoded, err := json.Marshal(nested)
		if err != nil {
			d.log.Warnf("序列化 sys_std payload 失败: %v", err)
			return
		}
		payloadBytes = encoded
	} else if _, ok := frame["message_info"]; !ok {
		d.log.Debugf("未知适配器帧类型 %v，已丢弃", frame["type"])
		return
	}

	msg, err := parseInboundPayload(payloadBytes, d.cfg.Platform)
	if err != nil {
		d.log.Warnf("解析适配器消息失败: %v", err)
		return
	}
	if msg.Platform == "" {
		msg.Platform = conn.platform
	}

	routeKey, err := platformio.RouteKeyFactory{}.FromSessionMessage(msg)
	if err != nil {
		d.log.Warnf("构造路由键失败: %v", err)
		return
	}
	// 缓存会话归属，供出站回写时推导 receiver（对应 to_maim_message）。
	if msg.SessionID == "" {
		// ChatBot.ReceiveMessage 会用同样的输入重算，结果一致；
		// 这里提前算出来是为了让驱动能把 session_id 映射回路由键。
		groupID := ""
		if msg.MessageInfo.GroupInfo != nil {
			groupID = msg.MessageInfo.GroupInfo.GroupID
		}
		if computed, idErr := datamodel.CalculateSessionID(
			msg.Platform, msg.MessageInfo.UserInfo.UserID, groupID, routeKey.AccountID, routeKey.Scope); idErr == nil {
			msg.SessionID = computed
		}
	}
	if msg.SessionID != "" {
		target := &serverTarget{routeKey: routeKey, seenAt: time.Now()}
		if msg.MessageInfo.GroupInfo != nil {
			target.groupID = msg.MessageInfo.GroupInfo.GroupID
			target.groupName = msg.MessageInfo.GroupInfo.GroupName
		}
		target.userID = msg.MessageInfo.UserInfo.UserID
		target.userNick = msg.MessageInfo.UserInfo.UserNickname
		d.targets.store(msg.SessionID, target)
	}
	received := time.Now()
	envelope := &platformio.InboundMessageEnvelope{
		RouteKey:          routeKey,
		DriverID:          d.Descriptor().DriverID,
		DriverKind:        platformio.DriverKindLegacy,
		ExternalMessageID: &msg.MessageID,
		SessionMessage:    msg,
		Payload:           frame,
		Metadata:          map[string]any{"connection_id": conn.id, "remote": conn.remote},
		ReceivedAt:        &received,
	}

	ctx := d.handlerContext()
	if d.OnEnvelope != nil {
		d.OnEnvelope(ctx, envelope)
		return
	}
	if d.OnMessage != nil {
		d.OnMessage(ctx, msg)
		return
	}
	d.log.Warnf("入站消息无处理器，已丢弃: connection=%s", conn.id)
}

// serverCustomTypeName 返回自定义消息类型名（对应 process_message 的两种判定）。
func serverCustomTypeName(frame map[string]any) string {
	if flag, ok := frame["is_custom_message"].(bool); ok && flag {
		if name, ok := frame["message_type_name"].(string); ok && strings.TrimSpace(name) != "" {
			return strings.TrimSpace(name)
		}
	}
	if name, ok := frame["message_type_name"].(string); ok && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	if typed, ok := frame["type"].(string); ok && strings.HasPrefix(typed, "custom_") {
		return strings.TrimPrefix(typed, "custom_")
	}
	return ""
}

// parseServerResponseFrame 把帧识别为出站回执，返回（请求 ID, 解析结果）。
//
// 兼容三种回传形态：
//   - {"type":"send_response","request_id":"x","status":"ok","actual_id":"y"}
//   - {"message_id":"x","success":true,"data":{"message_id":"y"}}
//   - {"content":{"type":"echo","echo":"x","actual_id":"y"}}（message_id_echo 风格）
//
// 判定刻意收紧：只有带 request_id / echo，或同时带“请求 ID + 状态类字段”时
// 才视为回执，避免把带顶层 message_id 的普通入站消息误判掉。
func parseServerResponseFrame(frame map[string]any) (string, *serverResponseFrame) {
	requestID := firstStringValue(frame, "request_id", "echo", "id")
	if requestID == "" {
		requestID = firstNestedStringValue(frame, "content", "echo")
	}
	hasExplicitID := requestID != ""

	if requestID == "" {
		requestID = strings.TrimSpace(asJSONString(frame["message_id"]))
	}
	if requestID == "" {
		return "", nil
	}

	hasStatus := hasAnyKey(frame, "status", "success", "ok", "actual_id", "data", "result", "code", "error")
	if !hasExplicitID && !hasStatus {
		// 只有裸 message_id（既无显式请求 ID 又无状态字段）不足以判定为回执。
		return "", nil
	}
	if _, isMessage := frame["message_info"]; isMessage && !hasStatus {
		return "", nil
	}

	response := &serverResponseFrame{raw: frame}
	response.ok = serverFrameOK(frame)
	response.actualID = firstStringValue(frame, "actual_id", "platform_message_id")
	if response.actualID == "" {
		response.actualID = firstNestedStringValue(frame, "content", "actual_id")
	}
	if response.actualID == "" {
		response.actualID = firstNestedStringValue(frame, "data", "message_id")
	}
	if response.actualID == "" {
		response.actualID = firstNestedStringValue(frame, "result", "message_id")
	}
	if !response.ok {
		response.err = firstStringValue(frame, "error", "message", "detail")
	}
	return requestID, response
}

// hasAnyKey 判断字典里是否存在任一给定键。
func hasAnyKey(frame map[string]any, keys ...string) bool {
	for _, key := range keys {
		if _, ok := frame[key]; ok {
			return true
		}
	}
	return false
}

// serverFrameOK 判断回执是否表示成功；缺省视为成功（多数适配器只在失败时带错误）。
func serverFrameOK(frame map[string]any) bool {
	switch value := frame["status"].(type) {
	case bool:
		return value
	case string:
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "ok", "success", "sent", "true", "1":
			return true
		case "":
			// 继续看其他字段。
		default:
			return false
		}
	}
	if value, ok := frame["success"].(bool); ok {
		return value
	}
	if value, ok := frame["ok"].(bool); ok {
		return value
	}
	if value, ok := frame["error"].(string); ok && strings.TrimSpace(value) != "" {
		return false
	}
	code := strings.TrimSpace(asJSONString(frame["code"]))
	if code != "" && code != "0" && code != "200" {
		return false
	}
	return true
}

// firstStringValue 依次尝试多个字符串键。
func firstStringValue(frame map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := frame[key]; ok {
			text := strings.TrimSpace(asJSONString(value))
			if text != "" {
				return text
			}
		}
	}
	return ""
}

// firstNestedStringValue 从嵌套对象里取字符串。
func firstNestedStringValue(frame map[string]any, object, key string) string {
	nested, ok := frame[object].(map[string]any)
	if !ok {
		return ""
	}
	return firstStringValue(nested, key)
}

// asJSONString 把 JSON 值转成字符串（数字统一去掉浮点尾巴）。
func asJSONString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case float64:
		if typed == float64(int64(typed)) {
			return strconv.FormatInt(int64(typed), 10)
		}
		return strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		return fmt.Sprint(typed)
	}
}

// handlerContext 返回回调用的上下文（Stop 之后退化为 Background，避免 nil）。
func (d *LegacyServerDriver) handlerContext() context.Context {
	if ctx := d.runContext(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// resolveResponse 把回执投递给对应的等待方。
//
// 对应 Python：message_id_echo 自定义处理器（适配器按 echo 原样回传请求 ID）。
func (d *LegacyServerDriver) resolveResponse(requestID string, response *serverResponseFrame) {
	if requestID == "" {
		return
	}
	d.mu.Lock()
	request, ok := d.pending[requestID]
	if ok {
		delete(d.pending, requestID)
	}
	d.mu.Unlock()
	if !ok {
		d.log.Debugf("收到无人等待的回执: request_id=%s", requestID)
		return
	}
	if !request.deliver(response) {
		d.log.Debugf("回执重复投递，已忽略: request_id=%s", requestID)
	}
}

// newServerRequestID 生成出站请求 ID（形如 wzai-<unixnano>-<seq>）。
func (d *LegacyServerDriver) newServerRequestID() string {
	seq := d.requestSeq.Add(1) - 1
	return fmt.Sprintf("wzai-%d-%d", time.Now().UnixNano(), seq)
}

// pickConnection 以 round-robin 选取一条活动连接。
//
// 对应 Python：WebSocketServer.send_message 只查 platform_websockets[platform]；
// Go 版允许多条同平台连接，按注册顺序轮转，优先平台匹配的连接。
func (d *LegacyServerDriver) pickConnection(platform string) (*serverConnection, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.healthy {
		return nil, ErrServerNotRunning
	}
	if len(d.order) == 0 {
		return nil, ErrNoAdapterConnection
	}

	wanted := strings.ToLower(strings.TrimSpace(platform))
	total := len(d.order)
	// 第一轮：优先平台匹配；第二轮：任意连接。
	for round := 0; round < 2; round++ {
		for offset := 0; offset < total; offset++ {
			index := (d.next + offset) % total
			conn, ok := d.conns[d.order[index]]
			if !ok || conn.closed.Load() {
				continue
			}
			if round == 0 && wanted != "" && strings.ToLower(conn.platform) != wanted {
				continue
			}
			d.next = (index + 1) % total
			return conn, nil
		}
	}
	return nil, ErrNoAdapterConnection
}

// SendOutbound 把出站消息封装成动作帧投递给适配器，并等待回执。
//
// 帧格式（载荷沿用 wire.go buildOutboundPayload，与 maim_message MessageBase
// 的 message_info / message_segment 结构一致）：
//
//	{"type":"sys_std","action":"send_message","request_id":"wzai-...","message_id":"wzai-...",
//	 "payload":{"message_info":{...},"message_segment":{...}}}
//
// 适配器需按 request_id（或 message_id / content.echo）回传回执帧；
// 超时时间取 cfg.ResponseTimeout（默认 10s）。
// 返回平台消息 ID：回执带 actual_id 时用它，否则回退内部请求 ID。
func (d *LegacyServerDriver) SendOutbound(ctx context.Context, sessionID string,
	components []datamodel.Component, opts platformio.OutboundOptions) (string, error) {
	if !d.Listening() {
		// 服务端没起 ⇒ 请求根本没发出去 ⇒ 确定未送达（可换绑定重发）。
		return "", driverDeliveryError(
			driverOutcomeNotSent("适配器服务端未启动", true),
			ErrServerNotRunning,
		)
	}

	platform := d.platformForSession(sessionID)
	conn, err := d.pickConnection(platform)
	if err != nil {
		// 没有可用连接 ⇒ 请求根本没发出去 ⇒ 确定未送达。
		return "", driverDeliveryError(
			driverOutcomeNotSent("没有可用的适配器连接", true),
			err,
		)
	}

	requestID := d.newServerRequestID()
	if opts.PlatformMessageID != nil && strings.TrimSpace(*opts.PlatformMessageID) != "" {
		requestID = strings.TrimSpace(*opts.PlatformMessageID)
	}

	payload := buildOutboundPayload(sessionID, components, opts)
	d.enrichOutboundInfo(payload, sessionID, platform)
	frame := map[string]any{
		"type":       "sys_std",
		"action":     "send_message",
		"request_id": requestID,
		"message_id": requestID,
		"payload":    payload,
	}
	if opts.ReplyTo != "" {
		frame["reply_to"] = opts.ReplyTo
	}

	response := make(chan *serverResponseFrame, 1)
	d.mu.Lock()
	if d.pending == nil {
		d.pending = map[string]*pendingRequest{}
	}
	d.pending[requestID] = &pendingRequest{conn: conn, ch: response}
	d.mu.Unlock()

	if _, err := conn.conn.WriteJSON(frame); err != nil {
		d.abandonRequest(requestID)
		// 写入失败：帧**没有完整交给适配器** ⇒ 确定未送达。
		// （连接在写一半时断掉的话，适配器可能收到了半截 —— 但那种情况
		//   适配器不会回执，最终会走超时分支 ⇒ ambiguous ✓）
		return "", driverDeliveryError(
			driverOutcomeNotSent("向适配器写入消息失败", true),
			fmt.Errorf("向适配器 %s 发送失败: %w", conn.id, err),
		)
	}

	timeout := d.cfg.ResponseTimeout
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var result *serverResponseFrame
	var fallbackErr error
	select {
	case result = <-response:
	case <-timer.C:
		// 超时也通过通道投递终态，保证与迟到回执之间只有一方生效。
		if request := d.takeRequest(requestID); request != nil {
			request.failWith(&serverResponseFrame{ok: false, timeout: true})
		}
		select {
		case result = <-response:
		default:
		}
		if result == nil {
			fallbackErr = fmt.Errorf("%w: request_id=%s (%s)", ErrResponseTimeout, requestID, timeout)
		}
	case <-ctx.Done():
		if request := d.takeRequest(requestID); request != nil {
			request.failWith(&serverResponseFrame{ok: false, cancelled: true, err: ctx.Err().Error()})
		}
		select {
		case result = <-response:
		default:
		}
		if result == nil {
			fallbackErr = ctx.Err()
		}
	}
	// 保险清理（多数路径已由 resolveResponse / 终态投递摘除）。
	d.abandonRequest(requestID)

	if fallbackErr != nil {
		// fallbackErr 有两种来源：
		//   - **回执超时**：请求已经交给适配器，平台**可能已经收下并显示了**
		//     ⇒ 可能已送达 ⇒ **禁止重发**；
		//   - **上下文取消**：同上，请求已经发出去了。
		if errors.Is(fallbackErr, context.Canceled) {
			return "", driverDeliveryError(
				driverOutcomeMayHaveSent("投递被取消：可能已送达，禁止重发", false),
				fallbackErr,
			)
		}
		return "", driverDeliveryError(
			driverOutcomeMayHaveSent("等待适配器回执超时：可能已送达，禁止重发", true),
			fallbackErr,
		)
	}
	if result.timeout {
		// 回执超时：平台可能已经收下 ⇒ 可能已送达，禁止重发。
		return "", driverDeliveryError(
			driverOutcomeMayHaveSent("等待适配器回执超时：可能已送达，禁止重发", true),
			fmt.Errorf("%w: request_id=%s (%s)", ErrResponseTimeout, requestID, timeout),
		)
	}
	if result.cancelled {
		// 适配器侧回报取消：请求已经发出去了 ⇒ 可能已送达。
		return "", driverDeliveryError(
			driverOutcomeMayHaveSent("投递被取消：可能已送达，禁止重发", false),
			fmt.Errorf("发送已取消: %s", result.err),
		)
	}
	if result.dropped {
		// 连接在投递过程中断了 ⇒ 平台可能已经收下 ⇒ 可能已送达。
		return "", driverDeliveryError(
			driverOutcomeMayHaveSent("适配器连接中断：可能已送达，禁止重发", true),
			fmt.Errorf("%w: %s", ErrNoAdapterConnection, result.err),
		)
	}
	if !result.ok {
		message := result.err
		if message == "" {
			message = "未提供错误信息"
		}
		// 适配器**显式回报失败** ⇒ 确定没送到（failed_definite ✓）。
		//
		// 是否瞬时（值得重试）由错误文本里的状态码决定：
		// 429/5xx ⇒ 瞬时（可重试）；401/404/4xx ⇒ 永久（重试也没用）。
		outcome := driverOutcomeNotSent("适配器明确拒绝发送：确定未送达", false)
		if code, ok := extractDriverStatusCode(message); ok {
			if code == 429 || (code >= 500 && code <= 599) {
				outcome.Retryable = true
				outcome.Reason = "适配器明确拒绝发送（限流/服务端错误）：确定未送达"
			}
		}
		return "", driverDeliveryError(
			outcome,
			fmt.Errorf("%w: %s", ErrAdapterRejected, message),
		)
	}
	if result.actualID != "" {
		return result.actualID, nil
	}
	return requestID, nil
}

// takeRequest 摘除并返回未决请求（不存在时返回 nil）。
func (d *LegacyServerDriver) takeRequest(requestID string) *pendingRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	request := d.pending[requestID]
	delete(d.pending, requestID)
	return request
}

// abandonRequest 清理未决请求（幂等；不投递结果，供写失败路径使用）。
func (d *LegacyServerDriver) abandonRequest(requestID string) {
	d.takeRequest(requestID)
}

// SessionPlatform 返回入站时缓存的会话所属平台与目标信息
// （诊断、应用层查询与测试用）。
func (d *LegacyServerDriver) SessionPlatform(sessionID string) (platform, groupID, userID string, ok bool) {
	target, exists := d.targets.get(sessionID)
	if !exists {
		return "", "", "", false
	}
	return target.routeKey.Platform, target.groupID, target.userID, true
}

// platformForSession 解析会话所属平台：优先应用层注入的 PlatformResolver，
// 其次是入站时缓存的会话归属，最后回退 cfg.Platform。
func (d *LegacyServerDriver) platformForSession(sessionID string) string {
	if d.PlatformResolver != nil {
		if platform := strings.ToLower(strings.TrimSpace(d.PlatformResolver(sessionID))); platform != "" {
			return platform
		}
	}
	if target, ok := d.targets.get(sessionID); ok && target.routeKey.Platform != "" {
		return target.routeKey.Platform
	}
	return strings.ToLower(strings.TrimSpace(d.cfg.Platform))
}

// enrichOutboundInfo 给出站报文的 message_info 补充平台与收发方字段。
//
// 对应 Python：SessionMessage.to_maim_message（maim_message MessageBase 的
// message_info 带 platform / message_id / group_info / user_info / sender_info /
// receiver_info；适配器据此判断发到哪个群或哪个私聊对象）。
func (d *LegacyServerDriver) enrichOutboundInfo(payload map[string]any, sessionID, platform string) {
	info, _ := payload["message_info"].(map[string]any)
	if info == nil {
		info = map[string]any{}
		payload["message_info"] = info
	}
	if platform != "" {
		info["platform"] = platform
	}
	target, ok := d.targets.get(sessionID)
	if !ok || target == nil {
		return
	}
	if target.routeKey.AccountID != "" {
		info["self_id"] = target.routeKey.AccountID
	}
	if target.groupID != "" {
		// 群聊：receiver 即该群（Python 版 receiver_info.group_info）。
		info["group_info"] = map[string]any{
			"platform":   platform,
			"group_id":   target.groupID,
			"group_name": target.groupName,
		}
		return
	}
	if target.userID != "" {
		// 私聊：机器人自身是 user_info，真正的接收者单列 receiver_info。
		info["receiver_info"] = map[string]any{
			"user_info": map[string]any{
				"platform":      platform,
				"user_id":       target.userID,
				"user_nickname": target.userNick,
			},
		}
	}
}

// CONTINUE-MARKER-1
