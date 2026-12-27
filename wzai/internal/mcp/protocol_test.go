// MCP JSON-RPC 分帧与握手测试（使用内存管道，不依赖外部进程）。
//
// 覆盖：
//   - initialize 握手与 notifications/initialized 通知；
//   - 请求-响应按 id 匹配；
//   - tools/list 分页发现；
//   - 违规噪声行被安全丢弃（stdio_filter 行为）；
//   - tools/call 结果与 isError 转换。
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer 在内存管道另一端扮演 MCP 服务器。
type fakeServer struct {
	mu       sync.Mutex
	handlers map[string]func(params json.RawMessage) any
	notes    []string
}

func newFakeServer() *fakeServer {
	return &fakeServer{handlers: map[string]func(json.RawMessage) any{}}
}

func (f *fakeServer) on(method string, h func(json.RawMessage) any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method] = h
}

// serve 读取请求行并写回响应行，直到输入关闭。
func (f *fakeServer) serve(in io.Reader, out io.Writer) {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		f.handleLine(out, scanner.Text())
	}
}

func (f *fakeServer) handleLine(out io.Writer, line string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	// 噪声行原样回写，用于验证客户端侧会丢弃它。
	if !strings.HasPrefix(trimmed, "{") {
		_, _ = io.WriteString(out, trimmed+"\n")
		return
	}
	var req RPCRequest
	if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		f.mu.Lock()
		f.notes = append(f.notes, req.Method)
		f.mu.Unlock()
		return
	}
	f.mu.Lock()
	handler, ok := f.handlers[req.Method]
	f.mu.Unlock()

	resp := RPCResponse{JSONRPC: JSONRPCVersion, ID: req.ID}
	if !ok {
		resp.Error = &RPCError{Code: CodeMethodNotFound, Message: "no handler: " + req.Method}
	} else {
		raw, err := json.Marshal(handler(req.Params))
		if err != nil {
			resp.Error = &RPCError{Code: CodeInternalError, Message: err.Error()}
		} else {
			resp.Result = raw
		}
	}
	encoded, err := json.Marshal(resp)
	if err != nil {
		return
	}
	_, _ = io.WriteString(out, string(encoded)+"\n")
}

// pipePair 是一对内存管道，模拟子进程的 stdin / stdout。
type pipePair struct {
	// 客户端写入 -> 服务器读取
	clientWrite *io.PipeWriter
	serverRead  *io.PipeReader
	// 服务器写入 -> 客户端读取
	serverWrite *io.PipeWriter
	clientRead  *io.PipeReader
}

func newPipePair() *pipePair {
	cr, cw := io.Pipe()
	sr, sw := io.Pipe()
	return &pipePair{clientWrite: cw, serverRead: cr, serverWrite: sw, clientRead: sr}
}

// TestHandshakeOverPipes 验证 initialize 握手、initialized 通知与响应路由。
func TestHandshakeOverPipes(t *testing.T) {
	pipes := newPipePair()
	server := newFakeServer()
	server.on(MethodInitialize, func(json.RawMessage) any {
		return InitializeResult{
			ProtocolVersion: MCPProtocolVersion,
			Capabilities:    ServerCapabilities{Tools: &ToolsCapability{}},
			ServerInfo:      Implementation{Name: "fake", Version: "0.1"},
		}
	})
	server.on(MethodToolsList, func(json.RawMessage) any {
		return ToolsListResult{Tools: []Tool{{Name: "echo", Description: "回声"}}}
	})
	go server.serve(pipes.serverRead, pipes.serverWrite)

	conn := NewConn(pipes.clientRead, pipes.clientWrite)
	t.Cleanup(func() {
		_ = conn.Close()
		_ = pipes.clientWrite.Close()
	})

	ctx, cancel := newTestContext()
	defer cancel()

	raw, err := conn.Call(ctx, MethodInitialize, InitializeParams{
		ProtocolVersion: MCPProtocolVersion,
		ClientInfo:      Implementation{Name: "wzai", Version: "1.0.0"},
	})
	if err != nil {
		t.Fatalf("initialize 调用失败: %v", err)
	}
	var result InitializeResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析 initialize 结果失败: %v", err)
	}
	if result.ProtocolVersion != MCPProtocolVersion {
		t.Fatalf("协议版本不符: %s", result.ProtocolVersion)
	}
	if result.Capabilities.Tools == nil {
		t.Fatal("服务端未声明 tools 能力")
	}

	if err := conn.Notify(MethodNotificationsInitialized, nil); err != nil {
		t.Fatalf("发送 initialized 通知失败: %v", err)
	}
	deadline := time.After(2 * time.Second)
	for {
		server.mu.Lock()
		count := len(server.notes)
		server.mu.Unlock()
		if count > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("服务端未收到 initialized 通知")
		case <-time.After(5 * time.Millisecond):
		}
	}

	// 后续请求 ID 递增且响应正确路由。
	raw2, err := conn.Call(ctx, MethodToolsList, map[string]any{})
	if err != nil {
		t.Fatalf("tools/list 调用失败: %v", err)
	}
	var list ToolsListResult
	if err := json.Unmarshal(raw2, &list); err != nil {
		t.Fatalf("解析 tools/list 失败: %v", err)
	}
	if len(list.Tools) != 1 || list.Tools[0].Name != "echo" {
		t.Fatalf("工具列表不符: %+v", list.Tools)
	}
}

// TestNoiseLineDiscarded 验证 stdio 噪声行不会中断连接（stdio_filter 行为）。
func TestNoiseLineDiscarded(t *testing.T) {
	pipes := newPipePair()
	server := newFakeServer()
	server.on(MethodPing, func(json.RawMessage) any { return map[string]any{} })
	go func() {
		// 先写入违规横幅，再进入正常处理循环。
		_, _ = io.WriteString(pipes.serverWrite, "Welcome to moegirl-wiki-mcp v1.2.3\n")
		server.serve(pipes.serverRead, pipes.serverWrite)
	}()

	conn := NewConn(pipes.clientRead, pipes.clientWrite)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := newTestContext()
	defer cancel()
	if _, err := conn.Call(ctx, MethodPing, nil); err != nil {
		t.Fatalf("噪声行后 ping 调用失败: %v", err)
	}
}

// TestServerInitiatedRequest 验证 roots/list 等服务器主动请求能被宿主回调处理。
func TestServerInitiatedRequest(t *testing.T) {
	pipes := newPipePair()
	conn := NewConn(pipes.clientRead, pipes.clientWrite)
	conn.SetHandler(MethodRootsList, func(_ context.Context, _ string, _ json.RawMessage) (any, error) {
		return ListRootsResult{Roots: []RootRuntimeConfig{{URI: "file:///a", Name: "a"}}}, nil
	})
	t.Cleanup(func() { _ = conn.Close() })

	// 服务器 -> 客户端发起 roots/list 请求，客户端应返回带 roots 的响应。
	if _, err := io.WriteString(pipes.serverWrite, `{"jsonrpc":"2.0","id":99,"method":"roots/list"}`+"\n"); err != nil {
		t.Fatalf("写入服务端请求失败: %v", err)
	}

	done := make(chan *RPCResponse, 1)
	go func() {
		scanner := bufio.NewScanner(pipes.serverRead)
		for scanner.Scan() {
			var resp RPCResponse
			if err := json.Unmarshal([]byte(scanner.Text()), &resp); err != nil {
				continue
			}
			if string(resp.ID) == "99" {
				done <- &resp
				return
			}
		}
	}()

	select {
	case resp := <-done:
		if resp.Error != nil {
			t.Fatalf("roots/list 返回错误: %v", resp.Error)
		}
		var result ListRootsResult
		if err := json.Unmarshal(resp.Result, &result); err != nil {
			t.Fatalf("解析 roots 结果失败: %v", err)
		}
		if len(result.Roots) != 1 || result.Roots[0].URI != "file:///a" {
			t.Fatalf("roots/list 结果不符: %+v", result.Roots)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到 roots/list 响应")
	}
}

// TestParseRPCMessage 验证协议解析的分支。
func TestParseRPCMessage(t *testing.T) {
	req, resp, err := ParseRPCMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatalf("解析请求失败: %v", err)
	}
	if resp != nil || req == nil || req.Method != "ping" {
		t.Fatalf("应识别为请求: req=%+v resp=%+v", req, resp)
	}

	req, resp, err = ParseRPCMessage([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	if err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if req != nil || resp == nil {
		t.Fatalf("应识别为响应: req=%+v resp=%+v", req, resp)
	}

	if _, _, err = ParseRPCMessage([]byte(`{"jsonrpc":"1.0","id":1,"method":"ping"}`)); err == nil {
		t.Fatal("非法协议版本应报错")
	}
	if _, _, err = ParseRPCMessage([]byte(`not json`)); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
}

// TestConnectionHandshakeAndPaging 验证 Connection 层的握手与分页发现。
func TestConnectionHandshakeAndPaging(t *testing.T) {
	caller := newFakeCaller()
	caller.on(MethodInitialize, func(json.RawMessage) (any, error) {
		return InitializeResult{
			ProtocolVersion: MCPProtocolVersion,
			Capabilities:    ServerCapabilities{Tools: &ToolsCapability{}, Resources: &ResourcesCapability{}},
			ServerInfo:      Implementation{Name: "fake2", Version: "1.0"},
		}, nil
	})
	caller.on(MethodToolsList, func(params json.RawMessage) (any, error) {
		var req struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(params, &req)
		if req.Cursor == "" {
			return ToolsListResult{Tools: []Tool{{Name: "a"}}, NextCursor: "p2"}, nil
		}
		return ToolsListResult{Tools: []Tool{{Name: "b"}}}, nil
	})
	caller.on(MethodResourcesList, func(json.RawMessage) (any, error) {
		return ResourcesListResult{Resources: []Resource{{URI: "file:///x", Name: "x"}}}, nil
	})
	caller.on(MethodResourcesTemplatesList, func(json.RawMessage) (any, error) {
		return nil, &RPCError{Code: CodeMethodNotFound, Message: "unsupported"}
	})

	conn := NewConnection(
		ServerRuntimeConfig{Name: "fake2", Transport: TransportStdio, Command: "x"},
		BuildClientRuntimeConfig(defaultMCPConfig()),
		nil, true,
	)

	ctx, cancel := newTestContext()
	defer cancel()
	if err := conn.initializeWith(ctx, caller); err != nil {
		t.Fatalf("握手失败: %v", err)
	}
	if err := conn.loadServerFeatures(ctx, conn.callerForTest()); err != nil {
		t.Fatalf("能力发现失败: %v", err)
	}
	tools := conn.Tools()
	if len(tools) != 2 || tools[0].Name != "a" || tools[1].Name != "b" {
		t.Fatalf("分页工具发现不符: %+v", tools)
	}
	if len(conn.Resources()) != 1 {
		t.Fatalf("资源发现不符: %+v", conn.Resources())
	}
	// list_resource_templates 未实现时按空集合处理，而不是失败。
	if len(conn.ResourceTemplates()) != 0 {
		t.Fatalf("模板应按空集合处理: %+v", conn.ResourceTemplates())
	}
	if !conn.SupportsTools() || !conn.SupportsResources() || conn.SupportsPrompts() {
		t.Fatal("能力判断不符")
	}
	if caller.lastNotify() != MethodNotificationsInitialized {
		t.Fatalf("initialize 后应发送 initialized 通知，实际: %s", caller.lastNotify())
	}
}

// TestCallToolResultConversion 验证 tools/call 结果转换与错误标记。
func TestCallToolResultConversion(t *testing.T) {
	caller := newFakeCaller()
	caller.on(MethodInitialize, func(json.RawMessage) (any, error) {
		return InitializeResult{ProtocolVersion: MCPProtocolVersion}, nil
	})
	caller.on(MethodToolsCall, func(params json.RawMessage) (any, error) {
		var req ToolsCallParams
		_ = json.Unmarshal(params, &req)
		if req.Name == "boom" {
			return ToolsCallResult{Content: []ContentBlock{{Type: "text", Text: "爆炸了"}}, IsError: true}, nil
		}
		if req.Name == "nope" {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "unknown tool"}
		}
		return ToolsCallResult{
			Content: []ContentBlock{
				{Type: "text", Text: "第一段"},
				{Type: "text", Text: "第二段"},
				{Type: "image", Data: "AAA", MimeType: "image/png"},
			},
			StructuredContent: map[string]any{"ok": true},
		}, nil
	})

	conn := NewConnection(
		ServerRuntimeConfig{Name: "fake3", Transport: TransportStdio, Command: "x", ReadTimeoutSeconds: 5},
		BuildClientRuntimeConfig(defaultMCPConfig()), nil, false,
	)
	ctx, cancel := newTestContext()
	defer cancel()
	if err := conn.initializeWith(ctx, caller); err != nil {
		t.Fatalf("握手失败: %v", err)
	}

	result, err := conn.CallTool(ctx, "ok", map[string]any{"a": 1})
	if err != nil {
		t.Fatalf("CallTool 失败: %v", err)
	}
	if !result.Success {
		t.Fatalf("应成功: %+v", result)
	}
	if result.Content != "第一段\n第二段" {
		t.Fatalf("文本拼接不符: %q", result.Content)
	}
	if len(result.ContentItems) != 3 || result.ContentItems[2].ContentType != "image" {
		t.Fatalf("内容项转换不符: %+v", result.ContentItems)
	}
	if result.Metadata["server_name"] != "fake3" {
		t.Fatalf("元数据缺少 server_name: %+v", result.Metadata)
	}

	failed, err := conn.CallTool(ctx, "boom", nil)
	if err != nil {
		t.Fatalf("CallTool(boom) 失败: %v", err)
	}
	if failed.Success || failed.ErrorMessage != "爆炸了" {
		t.Fatalf("isError 应映射为失败: %+v", failed)
	}

	missing, err := conn.CallTool(ctx, "nope", nil)
	if err != nil {
		t.Fatalf("CallTool(nope) 失败: %v", err)
	}
	if missing.Success {
		t.Fatal("未知工具应返回失败结果")
	}
}
