// 测试辅助：内存 Caller 与 Connection 注入点。
package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// fakeCaller 是内存中的 MCP 服务器，实现 Caller 接口。
type fakeCaller struct {
	mu       sync.Mutex
	handlers map[string]func(params json.RawMessage) (any, error)
	notes    []string
	calls    []string
	closed   bool
}

func newFakeCaller() *fakeCaller {
	return &fakeCaller{handlers: map[string]func(json.RawMessage) (any, error){}}
}

func (f *fakeCaller) on(method string, h func(params json.RawMessage) (any, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method] = h
}

func (f *fakeCaller) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	f.mu.Lock()
	f.calls = append(f.calls, method)
	handler, ok := f.handlers[method]
	f.mu.Unlock()
	if !ok {
		return nil, &RPCError{Code: CodeMethodNotFound, Message: "no handler: " + method}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	result, err := handler(raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (f *fakeCaller) Notify(method string, _ any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = append(f.notes, method)
	return nil
}

func (f *fakeCaller) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeCaller) lastNotify() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.notes) == 0 {
		return ""
	}
	return f.notes[len(f.notes)-1]
}

func (f *fakeCaller) calledMethods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.calls...)
}

// attachCaller 注入调用器并标记为已连接（仅测试使用）。
func (c *Connection) attachCaller(caller Caller) {
	c.mu.Lock()
	c.caller = caller
	c.connected = true
	c.mu.Unlock()
}

// initializeWith 执行握手（仅测试使用，跳过传输层）。
func (c *Connection) initializeWith(ctx context.Context, caller Caller) error {
	if err := c.initialize(ctx, caller); err != nil {
		return err
	}
	c.attachCaller(caller)
	return nil
}

// callerForTest 返回注入的调用器。
func (c *Connection) callerForTest() Caller {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.caller
}

// defaultMCPConfig 返回测试用的 MCP 配置快照。
func defaultMCPConfig() config.MCPConfig {
	return config.DefaultConfig().MCP
}

// newTestContext 创建带默认超时的上下文。
func newTestContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}
