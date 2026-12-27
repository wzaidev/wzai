// 单个 MCP 服务器的连接生命周期。
//
// 对应 Python 版 src/mcp_module/connection.py：
//   - 建立 stdio / streamable_http 传输；
//   - initialize 握手并记录服务端能力；
//   - 分页发现 tools / prompts / resources / resource templates；
//   - call_tool / read_resource / get_prompt；
//   - 关闭并释放资源。
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// log 是本包日志器。
var log = logger.Get("mcp_module")

// Caller 是会话层依赖的最小 JSON-RPC 调用能力。
//
// Conn（stdio）与 httpCaller（streamable-http）都实现了它，
// 测试可以用内存假实现替换。
type Caller interface {
	// Call 发送请求并等待响应。
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
	// Notify 发送通知（无响应）。
	Notify(method string, params any) error
	// Close 释放传输资源。
	Close() error
}

// Connection 管理单个 MCP 服务器的连接生命周期。
type Connection struct {
	config                   ServerRuntimeConfig
	clientConfig             ClientRuntimeConfig
	host                     *HostCallbacks
	discoverExtendedFeatures bool

	mu                sync.RWMutex
	caller            Caller
	stdio             *StdioHandle
	capabilities      *ServerCapabilities
	tools             []Tool
	prompts           []Prompt
	resources         []Resource
	resourceTemplates []ResourceTemplate
	protocolVersion   string
	serverInfo        Implementation
	lastError         string
	sessionID         string
	connected         bool
}

// NewConnection 创建连接对象。
//
// discoverExtendedFeatures 控制是否发现 Prompt 与 Resource，
// 对应 Python 版同名参数（服务层传 false 以缩短启动时间）。
func NewConnection(cfg ServerRuntimeConfig, clientCfg ClientRuntimeConfig, host *HostCallbacks, discoverExtendedFeatures bool) *Connection {
	if host == nil {
		host = &HostCallbacks{}
	}
	return &Connection{
		config:                   cfg,
		clientConfig:             clientCfg,
		host:                     host,
		discoverExtendedFeatures: discoverExtendedFeatures,
	}
}

// Config 返回服务器运行时配置。
func (c *Connection) Config() ServerRuntimeConfig { return c.config }

// ProtocolVersion 返回握手协商到的 MCP 协议版本。
func (c *Connection) ProtocolVersion() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.protocolVersion
}

// SessionID 返回当前 HTTP 会话标识（stdio 连接返回空串）。
func (c *Connection) SessionID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sessionID
}

// LastError 返回最近一次连接错误。
func (c *Connection) LastError() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastError
}

// IsConnected 返回连接状态。
func (c *Connection) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}

// Tools 返回已发现工具列表。
func (c *Connection) Tools() []Tool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Tool, len(c.tools))
	copy(out, c.tools)
	return out
}

// Prompts 返回已发现 Prompt 列表。
func (c *Connection) Prompts() []Prompt {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Prompt, len(c.prompts))
	copy(out, c.prompts)
	return out
}

// Resources 返回已发现 Resource 列表。
func (c *Connection) Resources() []Resource {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Resource, len(c.resources))
	copy(out, c.resources)
	return out
}

// ResourceTemplates 返回已发现 Resource Template 列表。
func (c *Connection) ResourceTemplates() []ResourceTemplate {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]ResourceTemplate, len(c.resourceTemplates))
	copy(out, c.resourceTemplates)
	return out
}

// Capabilities 返回服务端能力声明。
func (c *Connection) Capabilities() *ServerCapabilities {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.capabilities
}

// Connect 连接到 MCP 服务器并发现可用能力。
//
// 对应 Python 版 MCPConnection.connect。
func (c *Connection) Connect(ctx context.Context) error {
	transportTimeout := c.config.HTTPTimeout()
	if c.config.TransportType() == TransportStdio {
		transportTimeout = 30 * time.Second
	}
	connectCtx, cancel := context.WithTimeout(ctx, transportTimeout)
	defer cancel()

	caller, err := c.openTransport(connectCtx)
	if err != nil {
		c.setError(err)
		return err
	}

	if err := c.initialize(connectCtx, caller); err != nil {
		if closeErr := c.closeTransport(caller); closeErr != nil {
			log.Warnf("MCP 服务器 '%s' 关闭失败传输时出错: %v", c.config.Name, closeErr)
		}
		c.setError(err)
		return err
	}

	if err := c.loadServerFeatures(connectCtx, caller); err != nil {
		if closeErr := c.closeTransport(caller); closeErr != nil {
			log.Warnf("MCP 服务器 '%s' 关闭失败传输时出错: %v", c.config.Name, closeErr)
		}
		c.setError(err)
		return err
	}

	c.mu.Lock()
	c.caller = caller
	c.connected = true
	c.lastError = ""
	c.mu.Unlock()

	log.Infof("✓ MCP 服务器 '%s' 已连接 (工具 %d / Prompt %d / 资源 %d / 模板 %d)",
		c.config.Name, len(c.Tools()), len(c.Prompts()), len(c.Resources()), len(c.ResourceTemplates()))
	return nil
}

// closeTransport 关闭传输层资源并返回首个错误。
//
// stdio 传输下 caller.Close() 只关闭管道，子进程仍可能存活，
// 因此这里额外关闭 StdioHandle 以终止子进程并回收资源。
func (c *Connection) closeTransport(caller Caller) error {
	var firstErr error
	if caller != nil {
		if err := caller.Close(); err != nil {
			firstErr = err
		}
	}
	c.mu.Lock()
	stdio := c.stdio
	c.stdio = nil
	c.mu.Unlock()
	if stdio != nil {
		if err := stdio.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// openTransport 根据配置建立底层传输。
func (c *Connection) openTransport(ctx context.Context) (Caller, error) {
	switch c.config.TransportType() {
	case TransportStdio:
		handle, err := StartStdioProcess(c.config.Command, c.config.Args, c.config.Env)
		if err != nil {
			return nil, fmt.Errorf("MCP 服务器 '%s' 建立 stdio 传输失败: %w", c.config.Name, err)
		}
		conn := NewConn(handle.Stdout, handle.Stdin)
		c.attachHostCallbacks(conn)
		c.mu.Lock()
		c.stdio = handle
		c.mu.Unlock()
		// 子进程退出 / 管道断开时读循环会关闭 conn.Done()；必须同步把连接
		// 标记为断开，否则 connected 永远为 true，工具清单与状态页会一直
		// 显示一台已经死掉的服务器，模型还会继续调用它的工具。
		c.watchConn(conn)
		_ = ctx
		return conn, nil
	case TransportStreamableHTTP, TransportSSE:
		if c.config.URL == "" {
			return nil, fmt.Errorf("MCP 服务器 '%s' 缺少 %s url 配置", c.config.Name, c.config.Transport)
		}
		transport := NewHTTPTransport(c.config.URL, c.config.BuildHTTPHeaders(), c.config.HTTPTimeout())
		return &httpCaller{transport: transport, readTimeout: c.config.ReadTimeout()}, nil
	default:
		return nil, fmt.Errorf("MCP 服务器 '%s' 使用了未知传输类型: %s", c.config.Name, c.config.Transport)
	}
}

// watchConn 在底层 JSON-RPC 连接关闭（读循环退出）时把本连接标记为断开。
//
// 只有 stdio 传输有 *Conn；HTTP 传输是一次请求一次调用，没有长驻读循环。
// goroutine 以 conn.Done() 为退出条件，Close 时同样会正常结束，不泄漏。
func (c *Connection) watchConn(conn *Conn) {
	if conn == nil {
		return
	}
	go func() {
		<-conn.Done()
		c.markDisconnected()
	}()
}

// markDisconnected 把连接标记为断开（幂等），供读循环退出与调用失败路径共用。
func (c *Connection) markDisconnected() {
	c.mu.Lock()
	wasConnected := c.connected
	c.connected = false
	if wasConnected && c.lastError == "" {
		c.lastError = "MCP 连接已断开"
	}
	c.mu.Unlock()
	if wasConnected {
		log.Warnf("MCP 服务器 '%s' 连接已断开", c.config.Name)
	}
}

// markDisconnectedIfTransportClosed 在本次调用使用的是 *Conn 且它已关闭时，
// 立刻把连接标记为断开（不等 watchConn 的 goroutine 被调度）。
func (c *Connection) markDisconnectedIfTransportClosed(caller Caller) {
	conn, ok := caller.(*Conn)
	if !ok || conn == nil {
		return
	}
	select {
	case <-conn.Done():
		c.markDisconnected()
	default:
	}
}

// attachHostCallbacks 把宿主回调注册到 JSON-RPC 连接上。
func (c *Connection) attachHostCallbacks(conn *Conn) {
	if c.host == nil {
		return
	}
	if c.host.SamplingHandler != nil && c.clientConfig.EnableSampling {
		conn.SetHandler(MethodSamplingCreateMessage, func(ctx context.Context, _ string, params json.RawMessage) (any, error) {
			var req SamplingRequest
			if err := json.Unmarshal(params, &req); err != nil {
				return nil, fmt.Errorf("解析 sampling 请求失败: %w", err)
			}
			return c.host.SamplingHandler(ctx, &req)
		})
	}
	if c.host.ElicitationHandler != nil && c.clientConfig.EnableElicitation {
		conn.SetHandler(MethodElicitationCreate, func(ctx context.Context, _ string, params json.RawMessage) (any, error) {
			var req ElicitationRequest
			if err := json.Unmarshal(params, &req); err != nil {
				return nil, fmt.Errorf("解析 elicitation 请求失败: %w", err)
			}
			return c.host.ElicitationHandler(ctx, &req)
		})
	}
	if len(c.clientConfig.Roots) > 0 {
		conn.SetHandler(MethodRootsList, func(_ context.Context, _ string, _ json.RawMessage) (any, error) {
			return ListRootsResult{Roots: c.clientConfig.Roots}, nil
		})
	}
	conn.SetNotifyHandler(func(method string, params json.RawMessage) {
		if method == "notifications/message" && c.host.LoggingHandler != nil {
			var payload struct {
				Level  string          `json:"level"`
				Logger string          `json:"logger"`
				Data   json.RawMessage `json:"data"`
			}
			_ = json.Unmarshal(params, &payload)
			c.host.LoggingHandler(payload.Level, payload.Logger, payload.Data)
			return
		}
		if c.host.MessageHandler != nil {
			c.host.MessageHandler(method, params)
		}
	})
}
