// JSON-RPC 连接层：请求-响应匹配、通知分发。
//
// 对应 Python 版 mcp SDK 的 ClientSession 与 mcp_module/connection.py 中
// 会话初始化和分页能力发现的部分。
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

const (
	// maxFrameBytes 限制单条 JSON-RPC 帧的最大字节数，
	// 避免异常服务端用超长行耗尽客户端内存。
	maxFrameBytes = 4 << 20
	// maxConcurrentServerRequests 限制同时处理的服务端主动请求数量，
	// 避免慢处理器堆积导致内存与协程无界增长。
	maxConcurrentServerRequests = 32
)

// Handler 是服务端主动请求（sampling/roots/elicitation）的处理回调。
// 返回值作为 result 序列化回给服务器。
type Handler func(ctx context.Context, method string, params json.RawMessage) (any, error)

// Conn 是基于 io.ReadWriter 的 JSON-RPC 连接（换行分帧）。
type Conn struct {
	mu       sync.Mutex
	nextID   int64
	pending  map[int64]chan *RPCResponse
	handlers map[string]Handler

	reader      io.Reader
	readCloser  io.Closer
	writeCloser io.Closer
	writer      *bufio.Writer
	writeMu     sync.Mutex

	// handlerMu 保护 handlers 与 notifyHandler。
	handlerMu     sync.RWMutex
	notifyHandler func(method string, params json.RawMessage)

	closed     chan struct{}
	closedOnce sync.Once
	closeOnce  sync.Once
	closeErr   error

	// reqSem 限制并发处理的服务端请求数。
	reqSem chan struct{}
}

// NewConn 创建 JSON-RPC 连接并启动读取循环。
func NewConn(r io.ReadCloser, w io.WriteCloser) *Conn {
	c := &Conn{
		nextID:      1,
		pending:     make(map[int64]chan *RPCResponse),
		handlers:    make(map[string]Handler),
		reader:      r,
		readCloser:  r,
		writeCloser: w,
		writer:      bufio.NewWriter(w),
		closed:      make(chan struct{}),
		reqSem:      make(chan struct{}, maxConcurrentServerRequests),
	}
	go c.readLoop()
	return c
}

// SetHandler 注册服务端请求处理器（如 sampling/createMessage）。
func (c *Conn) SetHandler(method string, h Handler) {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	c.handlers[method] = h
}

// SetNotifyHandler 注册通知处理器。
//
// 通知处理器由读取循环回调，必须通过该方法注册以避免数据竞争。
func (c *Conn) SetNotifyHandler(h func(method string, params json.RawMessage)) {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	c.notifyHandler = h
}

// currentNotifyHandler 返回当前生效的通知处理器。
func (c *Conn) currentNotifyHandler() func(method string, params json.RawMessage) {
	c.handlerMu.RLock()
	defer c.handlerMu.RUnlock()
	return c.notifyHandler
}

// Close 关闭底层读写流。可重复调用，重复调用返回首次关闭的结果。
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.markClosed()
		var err error
		if c.readCloser != nil {
			if e := c.readCloser.Close(); e != nil {
				err = e
			}
		}
		if c.writeCloser != nil {
			if e := c.writeCloser.Close(); e != nil && err == nil {
				err = e
			}
		}
		c.closeErr = err
		// 清理未完成请求，避免 pending 表在连接关闭后无限增长。
		c.mu.Lock()
		for id := range c.pending {
			delete(c.pending, id)
		}
		c.mu.Unlock()
	})
	return c.closeErr
}

// markClosed 幂等地关闭连接信号。
func (c *Conn) markClosed() {
	c.closedOnce.Do(func() {
		close(c.closed)
	})
}

// Done 返回连接关闭信号。
func (c *Conn) Done() <-chan struct{} { return c.closed }

// Call 发送一次请求并等待响应。
func (c *Conn) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	var paramsRaw json.RawMessage
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("序列化请求参数失败: %w", err)
		}
		paramsRaw = raw
	}

	c.mu.Lock()
	id := c.nextID
	c.nextID++
	ch := make(chan *RPCResponse, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	idRaw, err := json.Marshal(id)
	if err != nil {
		c.removePending(id)
		return nil, fmt.Errorf("序列化请求 ID 失败: %w", err)
	}
	req := RPCRequest{JSONRPC: JSONRPCVersion, ID: idRaw, Method: method, Params: paramsRaw}
	if err := c.sendMessage(req); err != nil {
		c.removePending(id)
		return nil, fmt.Errorf("发送请求 %s 失败: %w", method, err)
	}

	select {
	case resp := <-ch:
		if resp == nil {
			return nil, fmt.Errorf("连接已关闭，请求 %s 被取消", method)
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.removePending(id)
		return nil, ctx.Err()
	case <-c.closed:
		c.removePending(id)
		return nil, fmt.Errorf("连接已关闭，请求 %s 被取消", method)
	}
}

// removePending 删除等待中的请求条目（超时或连接关闭时调用）。
func (c *Conn) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// Notify 发送一条通知（无响应）。
func (c *Conn) Notify(method string, params any) error {
	var paramsRaw json.RawMessage
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("序列化通知参数失败: %w", err)
		}
		paramsRaw = raw
	}
	return c.sendMessage(RPCNotification{JSONRPC: JSONRPCVersion, Method: method, Params: paramsRaw})
}

// sendMessage 把消息按行写入底层流。
func (c *Conn) sendMessage(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("序列化 JSON-RPC 消息失败: %w", err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.writer.Write(append(data, '\n')); err != nil {
		return err
	}
	return c.writer.Flush()
}

// readLoop 持续读取并分发消息。
func (c *Conn) readLoop() {
	reader := bufio.NewReaderSize(c.reader, 64*1024)
	for {
		line, err := readFrame(reader)
		if len(line) > 0 {
			c.dispatch(line)
		}
		if err != nil {
			// EOF 或读错误：结束循环并唤醒所有等待者。
			c.finish()
			return
		}
	}
}

// readFrame 读取一行 JSON-RPC 帧。
//
// 单帧超过 maxFrameBytes 时丢弃该帧并继续读取后续帧，
// 既不会耗尽内存，也不会因为一条坏帧让连接卡死。
func readFrame(reader *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(buf)+len(chunk) > maxFrameBytes {
			discarded := len(buf) + len(chunk)
			if err == nil {
				// 当前块已包含换行，超长帧到此结束，继续读取下一帧。
				log.Warnf("丢弃超过 %d 字节的 JSON-RPC 帧（共 %d 字节）", maxFrameBytes, discarded)
				return nil, nil
			}
			for {
				more, moreErr := reader.ReadSlice('\n')
				if moreErr == nil {
					discarded += len(more)
					break
				}
				if moreErr == bufio.ErrBufferFull {
					discarded += len(more)
					continue
				}
				log.Warnf("丢弃超过 %d 字节的 JSON-RPC 帧（共 %d 字节）", maxFrameBytes, discarded)
				return nil, moreErr
			}
			log.Warnf("丢弃超过 %d 字节的 JSON-RPC 帧（共 %d 字节）", maxFrameBytes, discarded)
			return nil, nil
		}
		buf = append(buf, chunk...)
		if err == nil {
			// 找到换行，帧读取完成。
			return buf, nil
		}
		if err == bufio.ErrBufferFull {
			// 缓冲已满但还没到换行，继续累积（受 maxFrameBytes 限制）。
			continue
		}
		return buf, err
	}
}

// finish 在读取循环退出时唤醒所有等待者并标记连接关闭。
func (c *Conn) finish() {
	c.mu.Lock()
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
	c.markClosed()
}

// dispatch 解析并分发一条消息。
func (c *Conn) dispatch(line []byte) {
	// 容错：按 JSON 起始符预筛（对应 stdio_filter 的行为）。
	trimmed := trimJSONSpace(line)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return
	}
	req, resp, err := ParseRPCMessage(trimmed)
	if err != nil {
		// 非法 JSON-RPC 行：丢弃（与 Python 版 stdio_filter 行为一致）。
		return
	}
	if resp != nil {
		c.deliverResponse(resp)
		return
	}
	if req != nil {
		if len(req.ID) > 0 && string(req.ID) != "null" {
			c.startRequest(req)
		} else if handler := c.currentNotifyHandler(); handler != nil {
			handler(req.Method, req.Params)
		}
	}
}

// startRequest 异步处理服务端主动请求。
//
// 处理器可能很慢（例如 sampling 需要调用宿主大模型），
// 若在读取循环内同步执行会阻塞响应投递，最终让整个连接卡死。
func (c *Conn) startRequest(req *RPCRequest) {
	select {
	case c.reqSem <- struct{}{}:
		go func() {
			defer func() { <-c.reqSem }()
			c.serveRequest(req)
		}()
	default:
		// 并发请求数超限：立即返回合法错误响应，避免无界堆积。
		resp := &RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error:   &RPCError{Code: CodeInternalError, Message: "服务端请求并发数超限"},
		}
		if err := c.sendMessage(resp); err != nil {
			log.Warnf("返回并发超限错误响应失败: %v", err)
		}
	}
}

// deliverResponse 将响应投递给等待者。
func (c *Conn) deliverResponse(resp *RPCResponse) {
	var id int64
	if err := json.Unmarshal(resp.ID, &id); err != nil {
		// 响应 ID 不是数字：无法关联到任何待处理请求，忽略即可。
		return
	}
	c.mu.Lock()
	ch, ok := c.pending[id]
	if ok {
		// 先摘除再投递，避免读取循环退出时关闭通道导致向已关闭通道发送。
		delete(c.pending, id)
	}
	c.mu.Unlock()
	if ok {
		ch <- resp
	}
}

// serveRequest 处理服务端主动请求。
func (c *Conn) serveRequest(req *RPCRequest) {
	c.handlerMu.RLock()
	h, ok := c.handlers[req.Method]
	c.handlerMu.RUnlock()

	var result json.RawMessage
	var rpcErr *RPCError
	if !ok {
		rpcErr = &RPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("方法未实现: %s", req.Method)}
	} else {
		res, err := h(context.Background(), req.Method, req.Params)
		if err != nil {
			rpcErr = &RPCError{Code: CodeInternalError, Message: err.Error()}
		} else {
			raw, err := json.Marshal(res)
			if err != nil {
				rpcErr = &RPCError{Code: CodeInternalError, Message: "序列化结果失败: " + err.Error()}
			} else {
				result = raw
			}
		}
	}

	resp := RPCResponse{JSONRPC: JSONRPCVersion, ID: req.ID}
	if rpcErr != nil {
		resp.Error = rpcErr
	} else {
		resp.Result = result
	}
	if err := c.sendMessage(resp); err != nil {
		log.Warnf("发送 JSON-RPC 响应失败: %v", err)
	}
}

// trimJSONSpace 去除行首尾空白。
func trimJSONSpace(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && isJSONSpace(b[start]) {
		start++
	}
	for end > start && isJSONSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}
