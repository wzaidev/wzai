// Streamable HTTP 传输测试：覆盖 JSON 响应与 SSE 响应两种模式。
package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestHTTPTransportJSONMode 验证 application/json 单帧响应路径。
func TestHTTPTransportJSONMode(t *testing.T) {
	var gotHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		if r.Method != http.MethodPost {
			t.Errorf("期望 POST，实际 %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "sess-123")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"protocolVersion": MCPProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "http-fake", "version": "0.1"},
			},
		})
	}))
	defer server.Close()

	transport := NewHTTPTransport(server.URL, map[string]string{"X-Test": "1"}, 2*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	resp, err := transport.Send(ctx, RPCRequest{
		JSONRPC: JSONRPCVersion,
		ID:      json.RawMessage("1"),
		Method:  MethodInitialize,
		Params:  json.RawMessage(`{"protocolVersion":"2025-06-18"}`),
	})
	if err != nil {
		t.Fatalf("HTTP 传输调用失败: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("不应有错误: %+v", resp.Error)
	}
	var result InitializeResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("解析结果失败: %v", err)
	}
	if result.ServerInfo.Name != "http-fake" {
		t.Fatalf("serverInfo 不符: %+v", result.ServerInfo)
	}
	if transport.SessionID() != "sess-123" {
		t.Fatalf("未捕获会话 ID: %s", transport.SessionID())
	}
	if gotHeaders.Get("Accept") == "" || !strings.Contains(gotHeaders.Get("Accept"), "text/event-stream") {
		t.Fatalf("缺少 Accept 头: %v", gotHeaders)
	}
	if gotHeaders.Get("X-Test") != "1" {
		t.Fatalf("自定义请求头未透传")
	}
}

// TestHTTPTransportSSEMode 验证 SSE 多帧响应中挑选出带 id 的响应帧。
func TestHTTPTransportSSEMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": ping\n\n")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"level\":\"info\"}}\n\n")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"tools\":[{\"name\":\"sse-tool\"}]}}\n\n")
	}))
	defer server.Close()

	transport := NewHTTPTransport(server.URL, nil, 2*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := transport.Send(ctx, RPCRequest{
		JSONRPC: JSONRPCVersion,
		ID:      json.RawMessage("7"),
		Method:  MethodToolsList,
	})
	if err != nil {
		t.Fatalf("SSE 传输失败: %v", err)
	}
	var result ToolsListResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("解析 SSE 结果失败: %v", err)
	}
	if len(result.Tools) != 1 || result.Tools[0].Name != "sse-tool" {
		t.Fatalf("SSE 工具不符: %+v", result.Tools)
	}
}

// TestHTTPTransportSessionPropagation 验证后续请求携带 Mcp-Session-Id。
func TestHTTPTransportSessionPropagation(t *testing.T) {
	var seen string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Mcp-Session-Id")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{}})
	}))
	defer server.Close()

	transport := NewHTTPTransport(server.URL, nil, 2*time.Second)
	transport.SetSessionID("abc")
	ctx := context.Background()
	if _, err := transport.Send(ctx, RPCRequest{JSONRPC: JSONRPCVersion, ID: json.RawMessage("1"), Method: MethodPing}); err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if seen != "abc" {
		t.Fatalf("会话 ID 未透传: %q", seen)
	}
}

// TestHTTPTransportNotificationNoBody 验证通知（无 id）返回 nil 响应。
func TestHTTPTransportNotificationNoBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	transport := NewHTTPTransport(server.URL, nil, 2*time.Second)
	caller := &httpCaller{transport: transport, readTimeout: time.Second}
	if err := caller.Notify(MethodNotificationsInitialized, nil); err != nil {
		t.Fatalf("通知发送失败: %v", err)
	}
}
