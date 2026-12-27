// 本文件对应 Python 版 src/agent/mcp_server.py：
// 向外部 Agent 提供 wzai 工具的 MCP 服务。
//
// Python 版使用临时 HTTP 端口 + Bearer 令牌；Go 版按本任务要求提供
// 基于 stdio 的最小 MCP 服务面，直接复用 contracts.ToolRegistry。

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/maibot/maibot/internal/contracts"
)

// MCP 协议版本（initialize 握手协商）。
const MCPProtocolVersion = "2025-06-18"

// EnvMCPSession 是传递给 MCP 子进程的会话 ID 环境变量名。
const EnvMCPSession = "WZAI_MCP_SESSION"

// MCP 常用方法名。
const (
	MCPMethodInitialize  = "initialize"
	MCPMethodInitialized = "notifications/initialized"
	MCPMethodToolsList   = "tools/list"
	MCPMethodToolsCall   = "tools/call"
	MCPMethodPing        = "ping"
)

// MCPServer 是最小 MCP stdio 服务，暴露注册表中的工具。
type MCPServer struct {
	registry  contracts.ToolRegistry
	sessionID string
	name      string

	mu sync.Mutex
}

// NewMCPServer 创建 MCP 服务；sessionID 会作为工具执行上下文的一部分。
func NewMCPServer(registry contracts.ToolRegistry, sessionID string) *MCPServer {
	return &MCPServer{registry: registry, sessionID: sessionID, name: "wzai-agent"}
}

// SessionID 返回服务绑定的会话 ID。
func (s *MCPServer) SessionID() string { return s.sessionID }

// Mount 返回 ACP session/new 中的 mcpServers 条目。
//
// 由于服务运行在 wzai 进程内，这里使用当前可执行文件的 mcp-stdio 子命令
// 启动一个 stdio 桥接；真实部署可替换为 HTTP 挂载。
func (s *MCPServer) Mount() map[string]any {
	executable, err := os.Executable()
	if err != nil {
		executable = "wzai"
	}
	return map[string]any{
		"type":    "stdio",
		"name":    s.name,
		"command": executable,
		"args":    []string{"mcp-stdio"},
		"env": []map[string]string{
			{"name": EnvMCPSession, "value": s.sessionID},
		},
	}
}

// Serve 在给定的读写流上运行 MCP 服务，直到 ctx 取消或流关闭。
func (s *MCPServer) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	reader := NewFrameReader(r)
	writer := NewFrameWriter(w)
	done := make(chan struct{})
	defer close(done)
	// 读阻塞在 ReadMessage 上时无法响应 ctx 取消；
	// 若底层流可关闭，则在取消时关闭它，避免协程泄漏。
	if closer, ok := r.(io.Closer); ok {
		go func() {
			select {
			case <-ctx.Done():
				_ = closer.Close()
			case <-done:
			}
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		data, err := reader.ReadMessage()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("读取 MCP 消息失败: %w", err)
		}
		req, _, err := ParseRPCMessage(data)
		if err != nil {
			// 非协议行直接忽略，避免第三方日志污染 stdio。
			continue
		}
		if req == nil || req.Method == "" {
			continue
		}
		if req.IsNotification() {
			// notifications/initialized 等通知无需响应。
			continue
		}
		response := s.handle(ctx, req)
		if response != nil {
			if err := writer.WriteMessage(response); err != nil {
				return fmt.Errorf("写入 MCP 响应失败: %w", err)
			}
		}
	}
}

// handle 处理一条 MCP 请求。
func (s *MCPServer) handle(ctx context.Context, req *RPCRequest) *RPCResponse {
	switch req.Method {
	case MCPMethodInitialize:
		return mustResponse(req.ID, map[string]any{
			"protocolVersion": MCPProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": s.name, "version": "1"},
		})
	case MCPMethodPing:
		return mustResponse(req.ID, map[string]any{})
	case MCPMethodToolsList:
		return mustResponse(req.ID, map[string]any{"tools": s.listTools()})
	case MCPMethodToolsCall:
		return s.callTool(ctx, req)
	default:
		return NewRPCErrorResponse(req.ID, CodeMethodNotFound, "MCP 方法未实现："+req.Method)
	}
}

// listTools 返回 MCP 工具定义。
func (s *MCPServer) listTools() []map[string]any {
	if s.registry == nil {
		return []map[string]any{}
	}
	tools := s.registry.List()
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		out = append(out, map[string]any{
			"name":        tool.Name(),
			"description": tool.Description(),
			"inputSchema": tool.Parameters(),
		})
	}
	return out
}

// callTool 执行工具并转换为 MCP CallToolResult。
func (s *MCPServer) callTool(ctx context.Context, req *RPCRequest) *RPCResponse {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return NewRPCErrorResponse(req.ID, CodeInvalidParams, "解析工具调用参数失败: "+err.Error())
	}
	if s.registry == nil {
		return NewRPCErrorResponse(req.ID, CodeInternalError, "工具注册表不可用")
	}
	tool, ok := s.registry.Get(params.Name)
	if !ok {
		return NewRPCErrorResponse(req.ID, CodeInvalidParams, "未知工具："+params.Name)
	}
	result, err := tool.Execute(ctx, params.Arguments)
	isError := false
	text := ""
	if err != nil {
		isError = true
		text = err.Error()
	} else {
		raw, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			isError = true
			text = marshalErr.Error()
		} else {
			text = string(raw)
		}
	}
	return mustResponse(req.ID, map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isError,
	})
}

func mustResponse(id json.RawMessage, result any) *RPCResponse {
	response, err := NewRPCResponse(id, result)
	if err != nil {
		return NewRPCErrorResponse(id, CodeInternalError, err.Error())
	}
	return response
}
