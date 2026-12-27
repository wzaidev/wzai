package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// MethodHandler 处理一个 Host ↔ Runner 的 RPC 请求，返回响应信封。
type MethodHandler func(ctx context.Context, env *Envelope) *Envelope

// RPCConn 是全双工 RPC 连接：双方都可发起 request 并等待 response，
// broadcast 单向分发。对应 Python 版 rpc_client.py / rpc_server.py 的公共语义。
type RPCConn struct {
	conn     *Conn
	codec    *jsonCodec
	idGen    *RequestIDGenerator
	log      *logger.Logger
	selfSide string // 诊断用：本端角色（host / runner）

	methodsMu sync.RWMutex
	methods   map[string]MethodHandler

	pendingMu sync.Mutex
	pending   map[int64]chan *Envelope

	// recvDeadErr 记录接收循环退出的原因（非空表示连接已不可用）。
	//
	// 为什么需要它：接收循环因协议违例（超大帧）或对端断开而退出后，
	// 连接实际上已经不可用了，但此后的 Call 仍然会把请求写出去，
	// 然后一直等到自己的超时才返回 —— 调用方白白等满整个超时，
	// 而且错误信息是「超时」，完全掩盖了真正的原因（接收循环早已退出）。
	//
	// 记录退出原因后，后续 Call 可以立即失败并把真实原因带出来。
	recvDeadErr error

	wg     sync.WaitGroup
	closed bool
}

// jsonCodec 保留占位以便将来替换编解码器（Python 版为 MsgPack）。
type jsonCodec struct{}

// NewRPCConn 在已有帧连接上建立 RPC 会话。
func NewRPCConn(conn *Conn, side string) *RPCConn {
	return &RPCConn{
		conn:     conn,
		codec:    &jsonCodec{},
		idGen:    NewRequestIDGenerator(1),
		log:      logger.Get("plugin_runtime.rpc." + side),
		selfSide: side,
		methods:  map[string]MethodHandler{},
		pending:  map[int64]chan *Envelope{},
	}
}

// RegisterMethod 注册本端处理的 RPC 方法。
func (c *RPCConn) RegisterMethod(method string, handler MethodHandler) {
	c.methodsMu.Lock()
	defer c.methodsMu.Unlock()
	c.methods[method] = handler
}

// Start 启动接收循环。
func (c *RPCConn) Start() {
	c.wg.Add(1)
	go c.recvLoop()
}

// Close 关闭连接并使所有等待中的请求超时失败。
func (c *RPCConn) Close() {
	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		return
	}
	c.closed = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()
	_ = c.conn.Close()
}

// Call 发送请求并等待响应。
func (c *RPCConn) Call(ctx context.Context, method, pluginID string, payload map[string]any, timeoutMS int) (*Envelope, error) {
	if timeoutMS <= 0 {
		timeoutMS = 30000
	}
	env := NewEnvelope(c.idGen.Next(), MessageRequest, method, pluginID, payload)
	env.TimeoutMS = timeoutMS
	data, err := EncodeEnvelope(env)
	if err != nil {
		return nil, err
	}

	ch := make(chan *Envelope, 1)
	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		return nil, NewRPCError(CodeUnknown, "连接已关闭", nil)
	}
	// 接收循环已经退出（例如收到超大帧这类协议违例）时，连接已不可用：
	// 立刻带着真实原因失败，而不是写出去再白等一个超时。
	dead := c.recvDeadErr
	if dead == nil {
		c.pending[env.RequestID] = ch
	}
	c.pendingMu.Unlock()
	if dead != nil {
		return nil, c.deadConnError(dead)
	}

	if err := c.conn.SendFrame(data); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, env.RequestID)
		c.pendingMu.Unlock()
		return nil, NewRPCError(CodeUnknown, "发送请求失败: "+err.Error(), nil)
	}

	timer := time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
	defer timer.Stop()
	select {
	case resp, ok := <-ch:
		if !ok {
			// 通道被关闭：连接断开。
			// 如果接收循环是因为协议违例（超大帧 / 截断帧）退出的，
			// 应当把**真实原因**带出来，而不是笼统地报「超时」——
			// E_TIMEOUT 会被熔断器当成插件无响应，掩盖真正的故障。
			c.pendingMu.Lock()
			dead := c.recvDeadErr
			c.pendingMu.Unlock()
			if dead != nil {
				return nil, c.deadConnError(dead)
			}
			return nil, NewRPCError(CodeTimeout, "连接关闭，请求被取消", nil)
		}
		if resp.Error != nil {
			return resp, RPCErrorFromDict(resp.Error)
		}
		return resp, nil
	case <-timer.C:
		c.pendingMu.Lock()
		delete(c.pending, env.RequestID)
		c.pendingMu.Unlock()
		return nil, NewRPCError(CodeTimeout, "请求 "+method+" 超时 ("+itoa(timeoutMS)+"ms)", nil)
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, env.RequestID)
		c.pendingMu.Unlock()
		return nil, NewRPCError(CodeUnknown, ctx.Err().Error(), nil)
	}
}

// Notify 发送单向广播消息，不等待响应。
func (c *RPCConn) Notify(method, pluginID string, payload map[string]any) error {
	if !c.connSafe() {
		return nil
	}
	env := NewEnvelope(c.idGen.Next(), MessageBroadcast, method, pluginID, payload)
	data, err := EncodeEnvelope(env)
	if err != nil {
		return err
	}
	return c.conn.SendFrame(data)
}

func (c *RPCConn) connSafe() bool {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	return !c.closed
}

func (c *RPCConn) recvLoop() {
	defer c.wg.Done()
	for {
		data, err := c.conn.RecvFrame()
		if err != nil {
			if !c.conn.IsClosed() {
				c.log.Infof("对端连接已断开: %v", err)
			}
			// 记录接收循环退出的原因，让此后的 Call 能立刻失败并
			// 带上真实原因，而不是干等一个超时。
			c.markRecvDead(err)
			c.failAllPending("连接关闭")
			return
		}
		env, err := DecodeEnvelope(data)
		if err != nil {
			// 负载解码失败不影响连接：帧结构是完好的，跳过这一帧，
			// 接收循环继续处理后续请求（与 Python 版 _recv_loop 一致）。
			c.log.Errorf("解码消息失败: %v", err)
			continue
		}
		switch env.MessageType {
		case MessageResponse:
			c.handleResponse(env)
		case MessageRequest:
			go c.handleRequest(env)
		case MessageBroadcast:
			go c.handleBroadcast(env)
		}
	}
}

// markRecvDead 记录接收循环的退出原因。
func (c *RPCConn) markRecvDead(err error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if c.recvDeadErr == nil {
		c.recvDeadErr = err
	}
}

// deadConnError 把「接收循环已退出」的原因包装成 RPC 错误。
//
// 错误码的区分很重要：
//   - 协议违例（超大帧 / 截断帧）：E_BAD_PAYLOAD —— 是插件发来的数据不合法，
//     不应该计入「插件无响应」的熔断计数；
//   - 对端正常断开 / IO 错误：E_PLUGIN_CRASHED —— 插件进程挂了，
//     应当计入熔断（与 ShouldRecordCircuitFailure 的语义一致）。
//
// 无论哪种，错误信息里都带上**真实原因**，而不是笼统的「超时」。
func (c *RPCConn) deadConnError(dead error) error {
	if errors.Is(dead, ErrFrameTooLarge) {
		return NewRPCError(CodeBadPayload, "连接不可用: "+dead.Error(), nil)
	}
	return NewRPCError(CodePluginCrashed, "连接不可用: "+dead.Error(), nil)
}

func (c *RPCConn) handleResponse(env *Envelope) {
	c.pendingMu.Lock()
	ch, ok := c.pending[env.RequestID]
	if ok {
		delete(c.pending, env.RequestID)
	}
	c.pendingMu.Unlock()
	if ok {
		ch <- env
		close(ch)
	}
}

func (c *RPCConn) handleRequest(env *Envelope) {
	// 注意：本协程由 recvLoop 以 `go c.handleRequest(env)` 直接派生，
	// 未经过 wg.Add(1)，因此这里绝不能调用 wg.Done()——否则会把
	// recvLoop 自身的计数递减，导致 `sync: negative WaitGroup counter` panic。
	c.methodsMu.RLock()
	handler, ok := c.methods[env.Method]
	c.methodsMu.RUnlock()

	var resp *Envelope
	if !ok {
		resp = env.MakeErrorResponse(CodeMethodNotAllowed, "未注册的方法: "+env.Method, nil)
	} else {
		resp = handler(context.Background(), env)
	}
	if resp == nil {
		resp = env.MakeErrorResponse(CodeUnknown, "处理器未返回响应", nil)
	}
	data, err := EncodeEnvelope(resp)
	if err != nil {
		c.log.Errorf("编码响应失败: %v", err)
		return
	}
	if err := c.conn.SendFrame(data); err != nil && !c.conn.IsClosed() {
		c.log.Errorf("发送响应失败: %v", err)
	}
}

func (c *RPCConn) handleBroadcast(env *Envelope) {
	c.methodsMu.RLock()
	handler, ok := c.methods[env.Method]
	c.methodsMu.RUnlock()
	if !ok {
		return
	}
	handler(context.Background(), env)
}

func (c *RPCConn) failAllPending(reason string) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	for id, ch := range c.pending {
		// 关闭通道让等待方以超时语义失败。
		close(ch)
		delete(c.pending, id)
	}
	_ = reason
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
