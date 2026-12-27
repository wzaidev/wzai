// Streamable HTTP 传输。
//
// 对应 Python 版 mcp.client.streamable_http.streamable_http_client：
//   - POST JSON-RPC 消息到服务器 URL；
//   - 请求头 Accept: application/json, text/event-stream；
//   - initialize 响应通过响应头 mcp-session-id 建立会话，后续请求携带该头；
//   - 响应体既可以是 application/json（单条响应），也可以是 SSE 流（多帧）。
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// httpLog 是 HTTP 传输的日志器。
var httpLog = logger.Get("mcp.http")

// maxHTTPResponseBytes 限制单个 HTTP 响应体的最大字节数，
// 避免异常服务端返回超大响应耗尽客户端内存。
const maxHTTPResponseBytes = 4 << 20

// HTTPTransport 是 streamable-HTTP 客户端传输。
type HTTPTransport struct {
	url            string
	headers        map[string]string
	client         *http.Client
	httpTimeout    time.Duration
	sseReadTimeout time.Duration

	mu        sync.Mutex
	sessionID string
}

// NewHTTPTransport 创建 HTTP 传输。
func NewHTTPTransport(url string, headers map[string]string, timeout time.Duration) *HTTPTransport {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &HTTPTransport{
		url:            url,
		headers:        headers,
		httpTimeout:    timeout,
		sseReadTimeout: 5 * time.Minute,
		client:         &http.Client{Timeout: timeout},
	}
}

// SetReadTimeout 设置 SSE 读取超时。
func (t *HTTPTransport) SetReadTimeout(d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if d > 0 {
		t.sseReadTimeout = d
	}
}

func (t *HTTPTransport) readTimeout() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sseReadTimeout
}

func (t *HTTPTransport) connectTimeout() time.Duration {
	if t.httpTimeout > 0 {
		return t.httpTimeout
	}
	return 30 * time.Second
}

// SetSessionID 手动注入会话 ID（测试或外部协商场景）。
func (t *HTTPTransport) SetSessionID(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sessionID = id
}

// SessionID 返回当前会话 ID。
func (t *HTTPTransport) SessionID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessionID
}

// Send 发送一条 JSON-RPC 消息。
//
// 请求消息（含 id）返回解析好的 *RPCResponse；通知返回 nil。
func (t *HTTPTransport) Send(ctx context.Context, msg any) (*RPCResponse, error) {
	data, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("序列化 HTTP JSON-RPC 消息失败: %w", err)
	}
	data = append(data, '\n')

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("创建 MCP HTTP 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	if sid := t.SessionID(); sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 MCP HTTP 服务器失败: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 400 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if readErr != nil {
			return nil, fmt.Errorf("MCP HTTP 服务器返回状态 %d（读取响应体失败: %v）", resp.StatusCode, readErr)
		}
		return nil, fmt.Errorf("MCP HTTP 服务器返回状态 %d: %s", resp.StatusCode, previewText(string(body)))
	}
	// 首次 initialize 响应携带会话 ID。
	if sid := resp.Header.Get("mcp-session-id"); sid != "" {
		t.mu.Lock()
		t.sessionID = sid
		t.mu.Unlock()
	}

	// 通知类请求通常返回 202/204，无 body。
	idRaw, err := json.Marshal(msgField(msg, "id"))
	if err != nil {
		return nil, fmt.Errorf("序列化请求 ID 失败: %w", err)
	}
	expectedID := strings.TrimSpace(string(idRaw))
	hasID := expectedID != "" && expectedID != "null"
	if !hasID {
		return nil, nil
	}

	contentType := resp.Header.Get("Content-Type")
	switch {
	case strings.Contains(contentType, "text/event-stream"):
		return t.readSSEResponse(resp.Body, expectedID)
	case strings.Contains(contentType, "application/json"):
		// 限制响应体大小，避免超大响应耗尽内存。
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPResponseBytes+1))
		if err != nil {
			return nil, fmt.Errorf("读取 MCP HTTP 响应失败: %w", err)
		}
		if len(body) > maxHTTPResponseBytes {
			return nil, fmt.Errorf("MCP HTTP 响应超过 %d 字节上限", maxHTTPResponseBytes)
		}
		var out RPCResponse
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fmt.Errorf("解析 MCP HTTP JSON 响应失败: %w", err)
		}
		return &out, nil
	default:
		return nil, fmt.Errorf("不支持的 MCP HTTP 响应类型: %s", contentType)
	}
}

// readSSEResponse 从 SSE 流中读取与本请求匹配的响应帧。
//
// expectedID 是本次请求的 ID：只有 ID 匹配的响应帧才会被返回，
// 避免把其它请求（或历史请求）的响应误当成本次结果。
func (t *HTTPTransport) readSSEResponse(body io.Reader, expectedID string) (*RPCResponse, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var dataLines []string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		case line == "":
			// 一帧结束。
			if len(dataLines) == 0 {
				continue
			}
			payload := strings.Join(dataLines, "\n")
			dataLines = nil
			trimmed := trimJSONSpace([]byte(payload))
			if len(trimmed) == 0 || trimmed[0] != '{' {
				continue
			}
			var resp RPCResponse
			if err := json.Unmarshal(trimmed, &resp); err != nil {
				continue
			}
			// 通知帧（无 id）跳过。
			if len(resp.ID) == 0 || string(resp.ID) == "null" {
				continue
			}
			// ID 不匹配的响应帧跳过，避免请求-响应错配。
			if expectedID != "" && expectedID != "null" && !sameRPCID(resp.ID, expectedID) {
				continue
			}
			return &resp, nil
		case strings.HasPrefix(line, ":"):
			// SSE 注释（心跳）忽略。
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("读取 MCP SSE 流失败: %w", err)
	}
	return nil, fmt.Errorf("MCP SSE 流结束但未返回响应")
}

// sameRPCID 判断响应 ID 是否与请求 ID 相同（数字按数值比较）。
func sameRPCID(actual json.RawMessage, expected string) bool {
	raw := strings.TrimSpace(string(actual))
	if raw == expected {
		return true
	}
	var left, right float64
	if json.Unmarshal(actual, &left) != nil {
		return false
	}
	if json.Unmarshal([]byte(expected), &right) != nil {
		return false
	}
	return left == right
}

// msgField 从 JSON-RPC 消息中提取字段（仅用于判断是否有 id）。
func msgField(msg any, field string) any {
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil
	}
	value, ok := probe[field]
	if !ok {
		return nil
	}
	var out any
	if err := json.Unmarshal(value, &out); err != nil {
		return nil
	}
	return out
}

// httpCallFunc 返回一个可注入 Conn 风格的调用函数，便于测试。
type httpCallFunc func(ctx context.Context, method string, params any) (json.RawMessage, error)

// httpCaller 让 HTTPTransport 满足 Caller 接口。
//
// streamable-http 是无连接的：每个请求是一次 POST，因此请求 id 固定为 1
// 并按响应帧返回，不需要 Conn 那样的 id 路由表。
type httpCaller struct {
	transport   *HTTPTransport
	readTimeout time.Duration
	mu          sync.Mutex
	nextID      int64
}

// Call 发送一次 JSON-RPC 请求并等待响应。
func (h *httpCaller) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.mu.Unlock()

	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("序列化请求参数失败: %w", err)
	}
	idRaw, err := json.Marshal(id)
	if err != nil {
		return nil, fmt.Errorf("序列化请求 ID 失败: %w", err)
	}
	req := RPCRequest{JSONRPC: JSONRPCVersion, ID: idRaw, Method: method, Params: raw}
	if params == nil {
		req.Params = nil
	}

	timeout := h.readTimeout
	if timeout <= 0 {
		timeout = h.transport.readTimeout()
	}
	callCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	resp, err := h.transport.Send(callCtx, req)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("MCP HTTP 传输未返回响应: %s", method)
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	return resp.Result, nil
}

// Notify 发送一条通知（HTTP 传输不等待响应体）。
func (h *httpCaller) Notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("序列化通知参数失败: %w", err)
	}
	notification := RPCNotification{JSONRPC: JSONRPCVersion, Method: method, Params: raw}
	if params == nil {
		notification.Params = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.transport.connectTimeout())
	defer cancel()
	_, err = h.transport.Send(ctx, notification)
	return err
}

// Close 释放传输资源（HTTP 传输无需持久连接，只清除会话）。
func (h *httpCaller) Close() error {
	h.transport.mu.Lock()
	h.transport.sessionID = ""
	h.transport.mu.Unlock()
	return nil
}

// asCall 返回与 Conn.Call 兼容的调用函数。
func (t *HTTPTransport) asCall() httpCallFunc {
	caller := &httpCaller{transport: t}
	return caller.Call
}
