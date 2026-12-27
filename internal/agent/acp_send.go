package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 的 send / _fail_transport 增量：
// 写入串行化、取得写锁前的排队超时与写出字节后的背压超时区分处理。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"
)

// rpcIDValue 把原始 JSON-RPC id 还原为可再编码的值。
func rpcIDValue(raw json.RawMessage) any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&v); err == nil {
		return v
	}
	return json.RawMessage(trimmed)
}

func (c *Connection) setWriteTimeout(timeout time.Duration) {
	c.writeTimeoutMu.Lock()
	c.writeTimeout = timeout
	c.writeTimeoutMu.Unlock()
}

func (c *Connection) getWriteTimeout() time.Duration {
	c.writeTimeoutMu.RLock()
	defer c.writeTimeoutMu.RUnlock()
	if c.writeTimeout <= 0 {
		return 30 * time.Second
	}
	return c.writeTimeout
}

func (c *Connection) setClosing(closing bool) {
	c.closingMu.Lock()
	c.closing = closing
	c.closingMu.Unlock()
}

func (c *Connection) isClosing() bool {
	c.closingMu.RLock()
	defer c.closingMu.RUnlock()
	return c.closing
}

// failTransport 记录首次失败并关闭底层传输，以打断可能阻塞的写入。
func (c *Connection) failTransport(err error) {
	if err == nil {
		err = errors.New("ACP 传输失败")
	}
	c.fail(err)
	if closer, ok := c.transport.(CloseTransport); ok {
		_ = closer.Close()
	}
}

// send 序列化并写入一条 JSON-RPC 帧。
//
// timeout < 0 表示调用方显式给的超时已过期（立即报“ACP 写入超时”）；
// timeout == 0 使用连接的写超时；timeout > 0 使用指定超时。
// beforeWrite 在取得写锁后调用，返回 nil 表示放弃本次写入（用于权限守卫）。
func (c *Connection) send(
	ctx context.Context,
	payload map[string]any,
	timeout time.Duration,
	beforeWrite func() map[string]any,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.transport == nil || c.isClosing() {
		return errors.New("ACP 连接未启动或正在关闭")
	}
	if err := c.Failure(); err != nil {
		return err
	}
	effectiveTimeout := c.getWriteTimeout()
	if timeout < 0 {
		return &ACPWriteTimeoutError{Message: "ACP 写入超时"}
	}
	if timeout > 0 {
		effectiveTimeout = timeout
	}
	deadline := time.Now().Add(effectiveTimeout)

	lockTimer := time.NewTimer(time.Until(deadline))
	defer lockTimer.Stop()
	select {
	case <-c.writeLock:
	case <-lockTimer.C:
		return &ACPWriteTimeoutError{Message: "ACP 写入锁等待超时"}
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { c.writeLock <- struct{}{} }()

	if c.isClosing() {
		return errors.New("ACP 连接未启动或正在关闭")
	}
	if err := c.Failure(); err != nil {
		return err
	}
	effectivePayload := payload
	if beforeWrite != nil {
		effectivePayload = beforeWrite()
		if effectivePayload == nil {
			return nil
		}
	}
	if remaining := time.Until(deadline); remaining <= 0 {
		return &ACPWriteTimeoutError{Message: "ACP 写入截止时间已到"}
	}
	data, err := EncodeFrame(effectivePayload)
	if err != nil {
		return err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return &ACPWriteTimeoutError{Message: "ACP 写入截止时间已到"}
	}
	writeDone := make(chan error, 1)
	go func() {
		_, writeErr := c.transport.Write(data)
		writeDone <- writeErr
	}()
	writeTimer := time.NewTimer(remaining)
	defer writeTimer.Stop()
	select {
	case writeErr := <-writeDone:
		return writeErr
	case <-writeTimer.C:
		timeoutErr := &ACPWriteTimeoutError{Message: "ACP stdin 写入超时，对端可能已停止读取管道"}
		c.failTransport(timeoutErr)
		return timeoutErr
	case <-ctx.Done():
		c.failTransport(ctx.Err())
		return ctx.Err()
	}
}
