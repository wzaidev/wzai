// 本文件对应 Python 版 src/agent/acp.py：
// ACP v1 双向 NDJSON 连接、握手、会话打开/恢复、模型选项、prompt 流式执行、
// 取消、服务端权限请求以及连接关闭。
//
// Python 版把待响应请求存在 asyncio.Future 中；Go 版用 map[int64]chan 保存，
// 读取循环收到响应后投递到对应 channel。

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/common/logger"
)

// 常用 ACP 方法名。
const (
	MethodInitialize        = "initialize"
	MethodSessionNew        = "session/new"
	MethodSessionResume     = "session/resume"
	MethodSessionPrompt     = "session/prompt"
	MethodSessionCancel     = "session/cancel"
	MethodSessionUpdate     = "session/update"
	MethodSessionClose      = "session/close"
	MethodSetConfigOption   = "session/set_config_option"
	MethodRequestPermission = "session/request_permission"
)

// defaultACPPermissionWait 是等待操作员批准 ACP 权限请求的默认时长。
//
// 与命令审批门的 AskWait（默认 30s）同量级：操作员需要时间看到卡片并裁决，
// 但也不能无限期挂住外部 Agent。
const defaultACPPermissionWait = 30 * time.Second

// PromptPart 是 session/prompt 中的内容块。
// 对应 Python 版 prompt 列表里的 {"type": "text"} / {"type": "image"}。
type PromptPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// TextPromptPart 构造文本块。
func TextPromptPart(text string) PromptPart { return PromptPart{Type: "text", Text: text} }

// ImagePromptPart 构造内联图片块，data 为 base64。
func ImagePromptPart(mimeType, data string) PromptPart {
	return PromptPart{Type: "image", MimeType: mimeType, Data: data}
}

// ConfigOption 是外部 Agent 公布的会话配置选项。
type ConfigOption struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"type,omitempty"`
	Category string `json:"category,omitempty"`
	Current  any    `json:"currentValue,omitempty"`
}

// MCPCapabilities 是外部 Agent 声明的 MCP 能力。
type MCPCapabilities struct {
	HTTP  bool `json:"http,omitempty"`
	Stdio bool `json:"stdio,omitempty"`
}

// PromptCapabilities 是外部 Agent 声明的输入能力。
type PromptCapabilities struct {
	Image bool `json:"image,omitempty"`
	Audio bool `json:"audio,omitempty"`
}

// AgentCapabilities 是 initialize 返回的能力集合。
type AgentCapabilities struct {
	MCPCapabilities     MCPCapabilities            `json:"mcpCapabilities"`
	PromptCapabilities  PromptCapabilities         `json:"promptCapabilities"`
	SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
	LoadSession         bool                       `json:"loadSession,omitempty"`
}

// Capabilities 是 initialize 的完整结果。
type Capabilities struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	// AuthMethods 是 initialize 返回的可用认证方式（供 -32000 认证错误指引）。
	AuthMethods []map[string]any `json:"-"`
	// Raw 保存 agentCapabilities 的原始字典，用于 resolve_resume_method 与 MCP 能力检查。
	Raw map[string]any `json:"-"`
}

// SupportsResume 判断外部 Agent 是否支持恢复会话（session/resume 或 loadSession）。
func (c *Capabilities) SupportsResume() bool {
	if c == nil {
		return false
	}
	if c.Raw != nil {
		return ResolveResumeMethod(c.Raw) != ""
	}
	if _, ok := c.AgentCapabilities.SessionCapabilities["resume"]; ok {
		return true
	}
	return c.AgentCapabilities.LoadSession
}

// SupportsClose 判断外部 Agent 是否支持关闭会话。
func (c *Capabilities) SupportsClose() bool {
	if c == nil {
		return false
	}
	_, ok := c.AgentCapabilities.SessionCapabilities["close"]
	return ok
}

// SupportsImage 判断外部 Agent 是否接受图片输入。
func (c *Capabilities) SupportsImage() bool {
	return c != nil && c.AgentCapabilities.PromptCapabilities.Image
}

// SessionInfo 是 session/new 或 session/resume 的结果。
type SessionInfo struct {
	SessionID     string         `json:"sessionId"`
	ConfigOptions []ConfigOption `json:"configOptions,omitempty"`
	Raw           map[string]any `json:"-"`
}

// PermissionApprover 是 ACP 权限请求的**人工授权入口**。
//
// 直接复用**命令审批门**（internal/authz.Gate）—— 不另造一套审批通道：
// 操作员已经在 WebUI 的审批页（以及 `human approvals` / `human approve`）里
// 处理命令审批了，ACP 权限请求走**同一条通道、同一个待办列表、同一份审计** ✓。
//
// 没有它会怎样：所有 ACP 权限请求一律**失败关闭**（不批准）✓ ——
// 外部 Agent 拿不到任何工具的授权。这是安全默认，不是缺陷。
type PermissionApprover interface {
	// Submit 提交一条待人工审批的请求，返回请求 ID。
	Submit(req authz.PendingRequest) string
	// Wait 等待该请求的人工决议。
	Wait(ctx context.Context, id string, timeout time.Duration) (authz.Decision, error)
}

// 编译期断言：命令审批门直接满足本接口 —— 无需适配层 ✓。
var _ PermissionApprover = (*authz.Gate)(nil)

// ConnectionOptions 是连接层可选参数。
type ConnectionOptions struct {
	// Timeout 用于握手、会话恢复、取消确认等控制请求，不限制任务执行时长。
	Timeout time.Duration
	// ClientName 是 initialize 时声明的客户端名称。
	ClientName string
	// OnUpdate 在收到 session/update 通知时调用；回调在读取协程中执行，必须快速返回。
	OnUpdate func(UpdateEvent)
	// OnNotification 接收未识别的通知。
	OnNotification func(method string, params json.RawMessage)
	// Approver 是外部 Agent 权限请求的人工授权入口。
	//
	// 为 nil 时：所有 session/request_permission 一律**失败关闭**
	// （回复 cancelled）—— 绝不自动批准 ✓。
	Approver PermissionApprover
	// ApprovalWait 是等待人工批准权限请求的最长时间；<=0 时用默认值。
	ApprovalWait time.Duration
	// SessionID 是这条连接使用的会话标识，用于把权限请求归到会话下。
	// 为空时用连接级默认值 "acp"。
	SessionID string

	// ---- MaiBot v1.5.0 增量选项 ----

	// WriteTimeout 是单次写入/背压超时；<=0 时默认 30s。
	WriteTimeout time.Duration
	// PermissionHandler 是外部 Agent 权限请求处理回调（AcpPermissionController.HandleRequest）。
	// 为 nil 时回退旧的 ApprovalWait/Approver 流程。
	PermissionHandler func(ctx context.Context, params map[string]any) (map[string]any, error)
	// PermissionGuardFactory 在收到权限请求当下同步捕获回合守卫。
	PermissionGuardFactory func(params map[string]any) func(result map[string]any) bool
	// PermissionDeliveryFailureFactory 捕获连接与投递失败回调（审批回执写超时等）。
	PermissionDeliveryFailureFactory func(conn *Connection, params map[string]any) func(reason string)
	// PermissionSendTimeout 是权限回执发送超时；<=0 时默认 10s。
	PermissionSendTimeout time.Duration
	// OnSessionUpdateParams 接收已解码的 session/update 原始参数（供 AcpAgent.HandleUpdate）。
	OnSessionUpdateParams func(params map[string]any)
}

type rpcResult struct {
	result json.RawMessage
	err    error
}

// Connection 是 ACP 连接，对应 Python 版 ACPConnection。
type Connection struct {
	transport Transport
	reader    *FrameReader
	writer    *FrameWriter
	opts      ConnectionOptions

	mu     sync.Mutex
	nextID int64
	// pending 保存等待响应的请求。
	pending map[int64]chan rpcResult
	// permSeq 是权限请求的序号，用来给每条请求生成独有的审批签名。
	permSeq uint64

	updateMu          sync.RWMutex
	onUpdate          func(UpdateEvent)
	onNotify          func(string, json.RawMessage)
	updateSubs        map[uint64]func(UpdateEvent)
	nextSubID         uint64
	capsMu            sync.RWMutex
	caps              *Capabilities
	authMethods       []map[string]any
	capabilitiesRaw   map[string]any
	remoteCwd         string
	writeTimeoutMu    sync.RWMutex
	writeTimeout      time.Duration
	writeLock         chan struct{}
	closingMu         sync.RWMutex
	closing           bool
	permSendTimeout   time.Duration
	failureMu         sync.Mutex
	failure           error
	closeOnce         sync.Once
	closeTransportMu  sync.Once
	closeTransportErr error
	done              chan struct{}
	readDone          chan struct{}
	stderrTail        func() []string

	// serverCtx 控制服务端请求处理协程（权限审批等）的生命周期；
	// Close 时取消并在限时窗口内等待其退出（对应 Python 取消 _server_tasks）。
	serverMu      sync.Mutex
	serverCtx     context.Context
	serverCancel  context.CancelFunc
	serverTasksWG sync.WaitGroup
}

// ACPWriteTimeoutError 表示 ACP stdin 写入或写锁等待超时，与对端断线 EOF
// 区分以便上层精确映射 504 / 审批投递失败。
type ACPWriteTimeoutError struct {
	Message string
}

func (e *ACPWriteTimeoutError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return "ACP 写入超时"
	}
	return e.Message
}

// NewACPWriteTimeoutError 构造写入超时错误。
func NewACPWriteTimeoutError(message string) *ACPWriteTimeoutError {
	return &ACPWriteTimeoutError{Message: message}
}

// NewConnection 创建连接并启动读取循环。
func NewConnection(transport Transport, opts ConnectionOptions) *Connection {
	if opts.Timeout <= 0 {
		opts.Timeout = 60 * time.Second
	}
	if opts.ClientName == "" {
		opts.ClientName = "wzai-agent"
	}
	writeTimeout := opts.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = 30 * time.Second
	}
	permSendTimeout := opts.PermissionSendTimeout
	if permSendTimeout <= 0 {
		permSendTimeout = 10 * time.Second
	}
	writeLock := make(chan struct{}, 1)
	writeLock <- struct{}{}
	serverCtx, serverCancel := context.WithCancel(context.Background())
	c := &Connection{
		opts:            opts,
		nextID:          0,
		pending:         make(map[int64]chan rpcResult),
		onUpdate:        opts.OnUpdate,
		onNotify:        opts.OnNotification,
		updateSubs:      make(map[uint64]func(UpdateEvent)),
		done:            make(chan struct{}),
		writeTimeout:    writeTimeout,
		writeLock:       writeLock,
		permSendTimeout: permSendTimeout,
		serverCtx:       serverCtx,
		serverCancel:    serverCancel,
	}
	if transport == nil {
		// 空传输会在读取协程里触发空指针，这里直接标记为失败状态。
		c.fail(errors.New("ACP 传输不能为空"))
		return c
	}
	c.transport = transport
	c.reader = NewFrameReader(transport)
	c.writer = NewFrameWriter(transport)
	if st, ok := transport.(*StdioTransport); ok {
		c.stderrTail = st.StderrTail
	}
	c.readDone = make(chan struct{})
	go func() {
		defer close(c.readDone)
		c.readLoop()
	}()
	return c
}

// runServerTask 派发一个受 serverCtx 控制的服务端请求处理协程。
// 关闭开始后不再接受新任务，避免关闭等待期间产生并发 Add/Wait 竞态。
func (c *Connection) runServerTask(fn func(ctx context.Context)) {
	if fn == nil {
		return
	}
	c.serverMu.Lock()
	if c.isClosing() {
		c.serverMu.Unlock()
		return
	}
	c.serverTasksWG.Add(1)
	serverCtx := c.serverCtx
	c.serverMu.Unlock()
	go func() {
		defer c.serverTasksWG.Done()
		ctx, cancel := context.WithCancel(serverCtx)
		defer cancel()
		fn(ctx)
	}()
}

// Done 返回连接结束信号。
func (c *Connection) Done() <-chan struct{} { return c.done }

// Failure 返回连接失败原因；正常关闭返回 nil。
func (c *Connection) Failure() error {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()
	return c.failure
}

// SetUpdateHandler 替换 session/update 回调。
func (c *Connection) SetUpdateHandler(fn func(UpdateEvent)) {
	c.updateMu.Lock()
	c.onUpdate = fn
	c.updateMu.Unlock()
}

// UpdateHandler 返回当前 session/update 回调。
func (c *Connection) UpdateHandler() func(UpdateEvent) {
	c.updateMu.RLock()
	defer c.updateMu.RUnlock()
	return c.onUpdate
}

// SubscribeUpdates 订阅 session/update 事件，返回取消订阅函数。
//
// 与 SetUpdateHandler 互不影响：默认回调（SetUpdateHandler 设置的）始终执行，
// 订阅者用于会话级并发隔离，避免多个并发请求互相覆盖同一个处理器槽位。
func (c *Connection) SubscribeUpdates(fn func(UpdateEvent)) func() {
	if fn == nil {
		return func() {}
	}
	c.updateMu.Lock()
	c.nextSubID++
	id := c.nextSubID
	c.updateSubs[id] = fn
	c.updateMu.Unlock()
	return func() {
		c.updateMu.Lock()
		delete(c.updateSubs, id)
		c.updateMu.Unlock()
	}
}

// Capabilities 返回最近一次 initialize 的能力声明。
func (c *Connection) Capabilities() *Capabilities {
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	return c.caps
}

// Initialize 执行 ACP v1 握手，对应 Python 版 ACPConnection.initialize。
func (c *Connection) Initialize(ctx context.Context, mcpPort int) (*Capabilities, error) {
	_ = mcpPort // Go 版工具服务走 stdio，端口仅保留参数以对齐 Python 调用方式。
	params := map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": c.opts.ClientName, "version": "1"},
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	}
	raw, err := c.requestWithTimeout(ctx, MethodInitialize, params, c.opts.Timeout)
	if err != nil {
		return nil, err
	}
	var caps Capabilities
	if err := json.Unmarshal(raw, &caps); err != nil {
		return nil, fmt.Errorf("解析 ACP initialize 结果失败: %w", err)
	}
	if caps.ProtocolVersion != 1 {
		return nil, errors.New("外部 Agent 未协商 ACP v1")
	}
	mcp := caps.AgentCapabilities.MCPCapabilities
	if !mcp.HTTP && !mcp.Stdio {
		return nil, errors.New("外部 Agent 未声明 MCP 能力，无法挂载 wzai 工具")
	}
	c.capsMu.Lock()
	c.caps = &caps
	c.capsMu.Unlock()
	return &caps, nil
}

// OpenSession 打开或恢复会话，对应 Python 版 ACPConnection.open_session。
//
// sessionID 非空时调用 session/resume；否则调用 session/new。
func (c *Connection) OpenSession(ctx context.Context, cwd string, mcpServers []map[string]any, sessionID string) (*SessionInfo, error) {
	if mcpServers == nil {
		mcpServers = []map[string]any{}
	}
	params := map[string]any{"cwd": cwd, "mcpServers": mcpServers}
	method := MethodSessionNew
	if sessionID != "" {
		method = MethodSessionResume
		params["sessionId"] = sessionID
	}
	raw, err := c.requestWithTimeout(ctx, method, params, c.opts.Timeout)
	if err != nil {
		return nil, err
	}
	var session SessionInfo
	if err := json.Unmarshal(raw, &session); err != nil {
		return nil, fmt.Errorf("解析 ACP 会话结果失败: %w", err)
	}
	if session.SessionID == "" {
		return nil, errors.New("外部 Agent 未返回 sessionId")
	}
	return &session, nil
}

// SelectModel 选择外部 Agent 的模型选项，对应 Python 版 ACPConnection.select_model。
func (c *Connection) SelectModel(ctx context.Context, model string, session *SessionInfo) error {
	if strings.TrimSpace(model) == "" {
		return nil
	}
	if session == nil {
		return errors.New("会话不存在，无法选择模型")
	}
	optionID := ""
	for _, option := range session.ConfigOptions {
		if option.Category == "model" || option.ID == "model" {
			if option.ID != "" {
				optionID = option.ID
			}
			break
		}
	}
	if optionID == "" {
		return errors.New("外部 Agent 未提供 model 配置选项")
	}
	_, err := c.requestWithTimeout(ctx, MethodSetConfigOption, map[string]any{
		"sessionId": session.SessionID,
		"configId":  optionID,
		"value":     model,
	}, c.opts.Timeout)
	return err
}

// Prompt 发送一轮任务，流式输出通过 OnUpdate 回调交付。
// 返回值是 ACP 的 stopReason。
func (c *Connection) Prompt(ctx context.Context, sessionID string, parts []PromptPart) (string, error) {
	if len(parts) == 0 {
		parts = []PromptPart{TextPromptPart("")}
	}
	raw, err := c.request(ctx, MethodSessionPrompt, map[string]any{
		"sessionId": sessionID,
		"prompt":    parts,
	})
	if err != nil {
		return "", err
	}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("解析 ACP prompt 结果失败: %w", err)
	}
	return result.StopReason, nil
}

// Cancel 发送 session/cancel 通知，对应 Python 版 notify("session/cancel")。
func (c *Connection) Cancel(ctx context.Context, sessionID string) error {
	return c.Notify(ctx, MethodSessionCancel, map[string]any{"sessionId": sessionID})
}

// CloseSession 请求外部 Agent 关闭会话；对端未声明能力时直接跳过。
func (c *Connection) CloseSession(ctx context.Context, sessionID string, timeout time.Duration) error {
	if sessionID == "" || !c.Capabilities().SupportsClose() {
		return nil
	}
	if timeout <= 0 {
		timeout = time.Second
	}
	_, err := c.requestWithTimeout(ctx, MethodSessionClose, map[string]any{"sessionId": sessionID}, timeout)
	return err
}

// Notify 发送通知。
func (c *Connection) Notify(ctx context.Context, method string, params any) error {
	return c.NotifyWithTimeout(ctx, method, params, 0)
}

// NotifyWithTimeout 发送通知并指定写入超时（timeout<=0 使用默认写超时）。
func (c *Connection) NotifyWithTimeout(ctx context.Context, method string, params any, timeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.Failure(); err != nil {
		return err
	}
	payload := map[string]any{"jsonrpc": JSONRPCVersion, "method": method}
	if params != nil {
		payload["params"] = params
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.closedError()
	default:
	}
	return c.send(ctx, payload, timeout, nil)
}

// Request 发送请求并等待响应，超时由 ctx 控制。
func (c *Connection) Request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.request(ctx, method, params)
}

func (c *Connection) requestWithTimeout(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return c.request(ctx, method, params)
}

func (c *Connection) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := c.Failure(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan rpcResult, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	payload := map[string]any{"jsonrpc": JSONRPCVersion, "id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	sendTimeout := c.getWriteTimeout()
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("ACP %s 超时（截止 %s），请求未重试: %w",
				method, deadline.Format(time.RFC3339), context.DeadlineExceeded)
		}
		if remaining < sendTimeout {
			sendTimeout = remaining
		}
	}
	if err := c.send(ctx, payload, sendTimeout, nil); err != nil {
		return nil, fmt.Errorf("发送 ACP 请求 %s 失败: %w", method, err)
	}

	select {
	case result := <-ch:
		return result.result, result.err
	case <-ctx.Done():
		details := ""
		if c.stderrTail != nil {
			if lines := c.stderrTail(); len(lines) > 0 {
				details = "\n外部进程 stderr：\n" + strings.Join(lines, "\n")
			}
		}
		// 只有真正带截止时间时才报告“超时”，否则按“被取消”描述，
		// 避免把调用方主动取消误报成固定超时。
		if deadline, ok := ctx.Deadline(); ok {
			return nil, fmt.Errorf("ACP %s 超时（截止 %s），请求未重试%s: %w",
				method, deadline.Format(time.RFC3339), details, ctx.Err())
		}
		return nil, fmt.Errorf("ACP %s 请求被取消%s: %w", method, details, ctx.Err())
	case <-c.done:
		return nil, c.closedError()
	}
}

// readLoop 持续读取并分发 JSON-RPC 消息，对应 Python 版 ACPConnection._read。
func (c *Connection) readLoop() {
	for {
		data, err := c.reader.ReadMessage()
		if err != nil {
			if errors.Is(err, io.EOF) {
				c.fail(c.closedError())
			} else {
				c.fail(fmt.Errorf("ACP 连接读取失败: %w", err))
			}
			return
		}
		req, resp, err := ParseRPCMessage(data)
		if err != nil {
			c.fail(err)
			return
		}
		if req != nil {
			c.dispatchRequest(req)
			continue
		}
		if resp != nil {
			c.deliverResponse(resp)
		}
	}
}

func (c *Connection) dispatchRequest(req *RPCRequest) {
	switch {
	case req.Method == MethodSessionUpdate:
		if c.opts.OnSessionUpdateParams != nil {
			c.opts.OnSessionUpdateParams(decodeParamsMap(req.Params))
		}
		var params json.RawMessage = req.Params
		event, err := ParseUpdate(params)
		if err != nil {
			return
		}
		c.updateMu.RLock()
		handler := c.onUpdate
		subs := make([]func(UpdateEvent), 0, len(c.updateSubs))
		for _, fn := range c.updateSubs {
			subs = append(subs, fn)
		}
		c.updateMu.RUnlock()
		if handler != nil {
			handler(*event)
		}
		for _, fn := range subs {
			fn(*event)
		}
	case !req.IsNotification():
		if req.Method == MethodRequestPermission && c.opts.PermissionHandler != nil {
			c.dispatchPermissionV15(req)
		} else {
			c.handleServerRequest(req)
		}
	default:
		c.updateMu.RLock()
		handler := c.onNotify
		c.updateMu.RUnlock()
		if handler != nil {
			handler(req.Method, req.Params)
		}
	}
}

// handleServerRequest 处理外部 Agent 主动发起的请求。
//
// session/request_permission **不再自动批准** ✓：
// ACP 客户端是**外部程序**（我们启动它，但它可以请求任何工具），
// 自动批准 = 第三方进程拿到我们核心工具的无条件授权 ✗。
//
// 现在改为走**已有的审批通道**（internal/authz 的审批门 ⇒ WebUI 审批页 /
// `human approve`）：操作员在已经在用的地方批 ✓，不另造一套 ✓。
//
// 无人应答 ⇒ **失败关闭**（回复 cancelled，不批准）✓。
// 批准只对**本次请求**有效 —— 不写入永久允许列表 ✓。
func (c *Connection) handleServerRequest(req *RPCRequest) {
	if req.Method == MethodRequestPermission {
		// 权限请求要等人工 ⇒ 不能占用读取协程（否则后续消息全部堵住）。
		// 单独起协程处理，响应通过 writer 写回；关闭时随 serverCtx 取消。
		c.runServerTask(func(ctx context.Context) {
			c.handlePermissionRequest(ctx, req)
		})
		return
	}
	payload := map[string]any{
		"jsonrpc": JSONRPCVersion,
		"id":      rpcIDValue(req.ID),
		"error": map[string]any{
			"code":    CodeMethodNotFound,
			"message": "客户端未提供此能力：" + req.Method,
		},
	}
	if err := c.send(context.Background(), payload, 2*time.Second, nil); err != nil {
		logger.Get("agent").Warnf("写入 ACP 响应失败: %v", err)
	}
}

// permissionRequestParams 是 session/request_permission 的请求参数。
type permissionRequestParams struct {
	SessionID  string `json:"sessionId"`
	ToolCallID string `json:"toolCallId"`
	Title      string `json:"title"`
	Options    []struct {
		OptionID string `json:"optionId"`
		Kind     string `json:"kind"`
		Name     string `json:"name"`
	} `json:"options"`
}

// handlePermissionRequest 把外部 Agent 的权限请求转成一条待审批请求，
// 等操作员在审批通道里裁决，再把结果回给客户端。
func (c *Connection) handlePermissionRequest(ctx context.Context, req *RPCRequest) {
	var params permissionRequestParams
	_ = json.Unmarshal(req.Params, &params)

	allowID, rejectID := selectPermissionOptions(params.Options)
	verdict := c.askOperatorForPermission(ctx, params)

	var result any
	switch verdict {
	case permissionApproved:
		if allowID != "" {
			// 只授权**本次**：选 allow_once 那个选项，不碰 allow_always ✓。
			result = map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": allowID}}
		} else {
			// 客户端没给允许选项 ⇒ 无从选择 ⇒ 失败关闭 ✓。
			result = map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
		}
	case permissionDenied:
		if rejectID != "" {
			// 操作员明确拒绝：如实回给客户端（它能据此提示用户）✓。
			result = map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": rejectID}}
		} else {
			result = map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
		}
	default:
		// 无人应答（超时/中断）⇒ 失败关闭 ✓。
		result = map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	}

	payload := map[string]any{
		"jsonrpc": JSONRPCVersion,
		"id":      rpcIDValue(req.ID),
		"result":  result,
	}
	if err := c.send(context.Background(), payload, 0, nil); err != nil {
		logger.Get("agent").Warnf("写入 ACP 权限响应失败: %v", err)
	}
}

// permissionVerdict 是权限请求的裁决结果。
type permissionVerdict int

const (
	// permissionUnanswered：没人应答（超时 / 通道中断 / 没有审批通道）⇒ 失败关闭。
	permissionUnanswered permissionVerdict = iota
	// permissionApproved：操作员批准。
	permissionApproved
	// permissionDenied：操作员明确拒绝。
	permissionDenied
)

// askOperatorForPermission 把权限请求交给审批门，等操作员裁决。
//
// 区分「操作员拒绝」与「没人应答」：前者可以如实回一个 reject 选项给客户端，
// 后者只能回 cancelled —— 两者都**不批准** ✓。
func (c *Connection) askOperatorForPermission(ctx context.Context, params permissionRequestParams) permissionVerdict {
	approver := c.opts.Approver
	if approver == nil {
		// 没有授权入口 ⇒ 一律不批准（失败关闭 ✓）。
		logger.Get("agent").Warnf("外部 Agent 请求权限但未接入审批通道，已拒绝（会话 %s）", c.sessionID())
		return permissionUnanswered
	}

	session := strings.TrimSpace(params.SessionID)
	if session == "" {
		session = c.sessionID()
	}

	id := approver.Submit(authz.PendingRequest{
		Session: session,
		Tool:    "acp_permission",
		Command: permissionSummary(params),
		// 每条权限请求都是**独立**的一次授权 ⇒ 给它独有的签名，
		// 否则审批门会按「同会话同命令」去重，把上一次的决议复用给这次 ✗。
		Signature: c.nextPermissionSignature(params),
		// 外部程序请求的权限一律按危险处理 ⇒ 必须人工裁决 ✓。
		Risk:    "dangerous",
		Reasons: []string{"外部 ACP Agent 请求工具授权，需要操作员批准（仅本次有效）"},
	})
	if id == "" {
		return permissionUnanswered
	}

	wait := c.opts.ApprovalWait
	if wait <= 0 {
		wait = defaultACPPermissionWait
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	decision, err := approver.Wait(waitCtx, id, wait)
	if err != nil {
		// 等待被中断 ⇒ **没人应答** ⇒ 失败关闭 ✓。
		logger.Get("agent").Warnf("外部 Agent 权限请求 %s 未获批准: %v", id, err)
		return permissionUnanswered
	}
	if !decision.Approved {
		// 只有**操作员明确拒绝**（Source == "human"）才回一个 reject 选项给客户端；
		// 超时（Source == "timeout"）与取消（Source == "cancelled"）都是
		// 「没人应答」⇒ 回 cancelled ✓。
		if decision.Source == "human" {
			logger.Get("agent").Warnf("外部 Agent 权限请求 %s 被操作员拒绝", id)
			return permissionDenied
		}
		logger.Get("agent").Warnf("外部 Agent 权限请求 %s 未获批准（来源 %s）", id, decision.Source)
		return permissionUnanswered
	}
	return permissionApproved
}

// nextPermissionSignature 为这条权限请求生成独有的审批签名。
//
// 作用：让审批门**不去重**这条请求 ——
// 审批门按「同会话同命令」去重（见 authz.Gate.Submit），
// 若不区分，两次内容相同的权限请求会共用一个待审批项，
// 于是第二次请求会**继承第一次的批准** ✗（那等于给了永久授权）。
func (c *Connection) nextPermissionSignature(params permissionRequestParams) string {
	c.mu.Lock()
	c.permSeq++
	seq := c.permSeq
	c.mu.Unlock()

	base := strings.TrimSpace(params.ToolCallID)
	if base == "" {
		base = "call"
	}
	return fmt.Sprintf("acp-perm:%s:%d", base, seq)
}

// selectPermissionOptions 从客户端给的选项里挑出「本次允许」与「拒绝」的 optionId。
//
// 优先选 allow_once（**只授权本次**）✓；退而求其次选其它允许类选项。
// 拒绝类选项（reject_once / reject_always）用于把「操作员拒绝」如实回给客户端。
func selectPermissionOptions(options []struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}) (allowID string, rejectID string) {
	for _, opt := range options {
		kind := strings.ToLower(strings.TrimSpace(opt.Kind))
		switch kind {
		case "allow_once":
			if allowID == "" {
				allowID = opt.OptionID
			}
		case "allow_always":
			// 兜底：客户端只提供 always 时也用它，但**只影响本次响应** ✓。
			if allowID == "" {
				allowID = opt.OptionID
			}
		case "reject_once", "reject_always":
			if rejectID == "" {
				rejectID = opt.OptionID
			}
		}
	}
	return allowID, rejectID
}

// permissionSummary 拼出送进审批请求的可读摘要。
func permissionSummary(params permissionRequestParams) string {
	parts := []string{"外部 ACP Agent 请求授权"}
	if title := strings.TrimSpace(params.Title); title != "" {
		parts = append(parts, "操作："+title)
	}
	if id := strings.TrimSpace(params.ToolCallID); id != "" {
		parts = append(parts, "工具调用："+id)
	}
	return strings.Join(parts, "；")
}

// sessionID 返回这条连接使用的会话标识。
func (c *Connection) sessionID() string {
	if id := strings.TrimSpace(c.opts.SessionID); id != "" {
		return id
	}
	return "acp"
}

func (c *Connection) deliverResponse(resp *RPCResponse) {
	var id int64
	if err := json.Unmarshal(resp.ID, &id); err != nil {
		return
	}
	c.mu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.mu.Unlock()
	if !ok {
		return
	}
	if resp.Error != nil {
		ch <- rpcResult{err: &ACPRequestError{
			ErrorData:   *resp.Error,
			AuthMethods: c.authMethodsSnapshot(),
		}}
		return
	}
	ch <- rpcResult{result: resp.Result}
}

func (c *Connection) authMethodsSnapshot() []map[string]any {
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	if len(c.authMethods) == 0 {
		return nil
	}
	out := make([]map[string]any, len(c.authMethods))
	copy(out, c.authMethods)
	return out
}

// fail 记录首次失败原因并唤醒所有等待者。
func (c *Connection) fail(err error) {
	c.closeOnce.Do(func() {
		c.failureMu.Lock()
		c.failure = err
		c.failureMu.Unlock()

		c.mu.Lock()
		pending := c.pending
		c.pending = make(map[int64]chan rpcResult)
		c.mu.Unlock()

		for _, ch := range pending {
			select {
			case ch <- rpcResult{err: err}:
			default:
			}
		}
		close(c.done)
	})
}

func (c *Connection) closedError() error {
	if err := c.Failure(); err != nil {
		return err
	}
	if c.stderrTail != nil {
		if lines := c.stderrTail(); len(lines) > 0 {
			return fmt.Errorf("ACP 连接已关闭\n%s", strings.Join(lines, "\n"))
		}
	}
	return errors.New("ACP 连接已关闭")
}

// Close 关闭连接，对应 Python 版 ACPConnection.close(1)。
//
// 底层传输关闭是幂等的：重复 Close 返回首次关闭结果，避免回收路径对已关连接误报。
func (c *Connection) Close() error {
	return c.CloseWithTimeout(acpCloseGrace)
}

// CloseWithTimeout 按 Python ACPConnection.close(timeout) 时序收尾：
//  1. 标记 closing，取消服务端请求任务（审批处理等）；
//  2. 先关闭 stdin（子进程传输）或直接关闭非子进程传输，立即打断潜在写背压；
//  3. 限时等待服务端请求任务退出 clamp(timeout, 0.2s, 1s)；
//  4. 执行进程树/传输关闭（StdioTransport 内部按其 close(timeout) 时序）；
//  5. 标记连接失败并唤醒等待者；
//  6. 限时等待读取协程退出 clamp(timeout, 0.2s, 1s)。
//
// 底层传输关闭是幂等的：重复调用返回首次关闭结果。
func (c *Connection) CloseWithTimeout(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = acpCloseGrace
	}
	c.setClosing(true)
	c.serverMu.Lock()
	if c.serverCancel != nil {
		c.serverCancel()
	}
	c.serverMu.Unlock()

	// 先关闭写入端：stdio 子进程只关 stdin 以保留后续进程树清理时序；
	// 内存管道 / Desktop 连接直接关闭传输以立即唤醒阻塞读写。
	if sc, ok := c.transport.(interface{ CloseStdin() }); ok {
		sc.CloseStdin()
	} else {
		c.closeTransportWithTimeout(timeout)
	}

	// 等待被取消的服务端请求任务退出（对应 Python _server_tasks gather 限时等待）。
	serverWait := clampCloseWait(timeout, 200*time.Millisecond, time.Second)
	serverDone := make(chan struct{})
	go func() {
		c.serverTasksWG.Wait()
		close(serverDone)
	}()
	select {
	case <-serverDone:
	case <-time.After(serverWait):
	}

	// 完整关闭底层传输 / 清理进程树。
	c.closeTransportWithTimeout(timeout)
	c.fail(errors.New("ACP 连接已关闭"))

	// 等待读取协程退出（对应 Python 取消 _reader 任务并限时等待）。
	if c.readDone != nil {
		select {
		case <-c.readDone:
		case <-time.After(serverWait):
		}
	}
	return c.closeTransportErr
}

func (c *Connection) closeTransportWithTimeout(timeout time.Duration) {
	c.closeTransportMu.Do(func() {
		if c.transport == nil {
			return
		}
		if closer, ok := c.transport.(interface{ CloseWithTimeout(time.Duration) error }); ok {
			c.closeTransportErr = closer.CloseWithTimeout(timeout)
			return
		}
		if closer, ok := c.transport.(CloseTransport); ok {
			c.closeTransportErr = closer.Close()
		}
	})
}
