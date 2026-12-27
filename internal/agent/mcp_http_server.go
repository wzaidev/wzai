package agent

// 本文件对应 MaiBot v1.5.0 src/agent/mcp_server.py：
// 向外部 ACP Agent 提供工具的本机 Streamable HTTP MCP 服务（临时端口 + Bearer 令牌）。
//
// 语义对齐：
//   - 仅监听 127.0.0.1；端口 0 自动分配；
//   - 独立随机 Bearer 令牌（常量时间比较），Authorization 不匹配返回 401；
//   - Host 头必须匹配 127.0.0.1:<实际端口>（DNS rebinding 防护）；
//   - GET 返回 405 Allow: POST；通知请求返回 202 无正文；
//   - initialize / ping / tools/list / tools/call 以 JSON 响应；
//   - Start 返回 ACP session/new 使用的 http mount（含 Authorization header）；
//   - Close 幂等关闭 HTTP 服务与监听套接字。

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// MCPToolProvider 是 HTTP MCP 服务聚合的工具提供者接口。
type MCPToolProvider interface {
	MCPListTools(ctx context.Context, sessionID string) ([]map[string]any, error)
	// MCPCallTool 返回 (CallToolResult, handled, error)；handled=false 表示该提供者不认识此工具。
	MCPCallTool(ctx context.Context, sessionID, name string, args map[string]any) (map[string]any, bool, error)
}

// ToolMCPServer 是临时本机 HTTP MCP 服务（对应 Python ToolMCPServer）。
type ToolMCPServer struct {
	providers []MCPToolProvider
	sessionID string
	timeout   time.Duration
	bindPort  int
	token     string

	mu       sync.Mutex
	port     int
	url      string
	listener net.Listener
	server   *http.Server
	done     chan struct{}
	mounted  bool
	log      *logger.Logger
}

// NewToolMCPServer 创建 HTTP MCP 服务；port=0 自动分配本机回环端口。
func NewToolMCPServer(providers []MCPToolProvider, sessionID string, timeout time.Duration, port int) *ToolMCPServer {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		tokenBytes = []byte(fmt.Sprint(time.Now().UnixNano()))
	}
	return &ToolMCPServer{
		providers: append([]MCPToolProvider(nil), providers...),
		sessionID: sessionID,
		timeout:   timeout,
		bindPort:  port,
		token:     base64.RawURLEncoding.EncodeToString(tokenBytes),
		log:       logger.Get("agent.mcp"),
	}
}

// SessionID 返回服务绑定的会话 ID。
func (s *ToolMCPServer) SessionID() string { return s.sessionID }

// Token 返回当前 Bearer 令牌。
func (s *ToolMCPServer) Token() string { return s.token }

// Port 返回实际监听端口（未启动返回 0）。
func (s *ToolMCPServer) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.port
}

// URL 返回本机 MCP 地址（未启动返回空）。
func (s *ToolMCPServer) URL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.url
}

// Mount 返回 ACP session/new 使用的 http 挂载条目（未启动返回 nil）。
func (s *ToolMCPServer) Mount() map[string]any {
	s.mu.Lock()
	url := s.url
	s.mu.Unlock()
	if url == "" {
		return nil
	}
	return map[string]any{
		"type": "http",
		"name": "maibot-agent",
		"url":  url,
		"headers": []any{
			map[string]any{"name": "Authorization", "value": "Bearer " + s.token},
		},
	}
}

func (s *ToolMCPServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	port := s.Port()
	allowedHost := fmt.Sprintf("127.0.0.1:%d", port)
	if r.Host != allowedHost {
		http.Error(w, "invalid host", http.StatusForbidden)
		return
	}
	auth := r.Header.Get("Authorization")
	expected := "Bearer " + s.token
	if subtle.ConstantTimeCompare([]byte(auth), []byte(expected)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		http.Error(w, "读取请求失败", http.StatusBadRequest)
		return
	}
	req, _, err := ParseRPCMessage(body)
	if err != nil || req == nil {
		writeJSONResponse(w, http.StatusBadRequest, map[string]any{
			"jsonrpc": "2.0",
			"id":      nil,
			"error":   map[string]any{"code": CodeParseError, "message": "无效的 JSON-RPC 请求"},
		})
		return
	}
	if req.IsNotification() {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rpcErr := s.dispatchMCP(r.Context(), req)
	if rpcErr != nil {
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"jsonrpc": JSONRPCVersion,
			"id":      rpcIDValue(req.ID),
			"error": map[string]any{
				"code":    rpcErr.Code,
				"message": rpcErr.Message,
			},
		})
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"jsonrpc": JSONRPCVersion,
		"id":      rpcIDValue(req.ID),
		"result":  result,
	})
}

func (s *ToolMCPServer) dispatchMCP(ctx context.Context, req *RPCRequest) (any, *RPCError) {
	switch req.Method {
	case MCPMethodInitialize:
		return map[string]any{
			"protocolVersion": MCPProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "maibot-agent", "version": "1"},
		}, nil
	case MCPMethodPing:
		return map[string]any{}, nil
	case MCPMethodToolsList:
		tools := make([]map[string]any, 0)
		for _, provider := range s.providers {
			if provider == nil {
				continue
			}
			listed, err := provider.MCPListTools(ctx, s.sessionID)
			if err != nil {
				return nil, &RPCError{Code: CodeInternalError, Message: err.Error()}
			}
			tools = append(tools, listed...)
		}
		return map[string]any{"tools": tools}, nil
	case MCPMethodToolsCall:
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		dec := json.NewDecoder(strings.NewReader(string(req.Params)))
		dec.UseNumber()
		if err := dec.Decode(&params); err != nil {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "解析工具调用参数失败: " + err.Error()}
		}
		handled := false
		callResult := map[string]any(nil)
		for _, provider := range s.providers {
			if provider == nil {
				continue
			}
			result, ok, err := provider.MCPCallTool(ctx, s.sessionID, params.Name, params.Arguments)
			if !ok {
				continue
			}
			handled = true
			if err != nil {
				callResult = map[string]any{
					"content": []any{map[string]any{"type": "text", "text": err.Error()}},
					"isError": true,
				}
			} else {
				callResult = result
			}
			break
		}
		if !handled {
			callResult = map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "未知工具：" + params.Name}},
				"isError": true,
			}
		}
		return callResult, nil
	default:
		return nil, &RPCError{Code: CodeMethodNotFound, Message: "MCP 方法未实现：" + req.Method}
	}
}

func writeJSONResponse(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

// Start 启动 HTTP MCP 服务并返回 ACP http mount。
func (s *ToolMCPServer) Start(ctx context.Context) (map[string]any, error) {
	s.mu.Lock()
	if s.listener != nil {
		mount := map[string]any{
			"type": "http",
			"name": "maibot-agent",
			"url":  s.url,
			"headers": []any{
				map[string]any{"name": "Authorization", "value": "Bearer " + s.token},
			},
		}
		s.mu.Unlock()
		return mount, nil
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.bindPort))
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok {
		s.port = tcpAddr.Port
	}
	port := s.port
	s.url = fmt.Sprintf("http://127.0.0.1:%d/mcp", port)
	server := &http.Server{Handler: http.HandlerFunc(s.handleMCP)}
	s.listener = listener
	s.server = server
	s.done = make(chan struct{})
	done := s.done
	s.mounted = true
	s.mu.Unlock()

	go func() {
		defer close(done)
		err := server.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			s.log.Debugf("MCP HTTP 服务退出: %v", err)
		}
	}()
	return s.Mount(), nil
}

// Close 关闭 HTTP MCP 服务与监听套接字（幂等）。
func (s *ToolMCPServer) Close(ctx context.Context) error {
	s.mu.Lock()
	server := s.server
	listener := s.listener
	done := s.done
	timeout := s.timeout
	s.server = nil
	s.listener = nil
	s.done = nil
	s.mounted = false
	s.url = ""
	s.port = 0
	s.mu.Unlock()
	if server == nil && listener == nil {
		return nil
	}
	shutdownTimeout := timeout
	if shutdownTimeout <= 0 || shutdownTimeout > time.Second {
		shutdownTimeout = time.Second
	}
	if ctx == nil {
		ctx = context.Background()
	}
	shutdownCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	err := server.Shutdown(shutdownCtx)
	cancel()
	if err != nil {
		_ = server.Close()
	}
	if listener != nil {
		_ = listener.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(shutdownTimeout):
		}
	}
	return err
}
