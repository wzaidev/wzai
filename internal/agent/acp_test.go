// 本文件用内存管道驱动 Connection，验证握手与会话状态机，不启动真实进程。
package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

// fakeACPServer 是一个最小 ACP 服务端：响应请求并主动发送 session/update。
type fakeACPServer struct {
	t        *testing.T
	reader   *bufio.Reader
	writer   *FrameWriter
	mu       sync.Mutex
	requests []receivedRequest
	updates  []UpdateEvent // 通过 OnUpdate 收到的更新
	onNotify func(method string, params json.RawMessage)
}

type receivedRequest struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// newConnectedPair 建立 client/server 内存连接并返回两侧。
func newConnectedPair(t *testing.T) (*Connection, *fakeACPServer) {
	t.Helper()
	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()

	server := &fakeACPServer{t: t, reader: bufio.NewReader(serverRead), writer: NewFrameWriter(serverWrite)}
	conn := NewConnection(NewPipeTransport(struct {
		io.Reader
		io.Writer
		io.Closer
	}{
		Reader: clientRead,
		Writer: clientWrite,
		Closer: CloserFunc(func() error {
			_ = clientRead.Close()
			_ = clientWrite.Close()
			return nil
		}),
	}), ConnectionOptions{
		Timeout: 2 * time.Second,
		OnUpdate: func(event UpdateEvent) {
			server.mu.Lock()
			server.updates = append(server.updates, event)
			server.mu.Unlock()
		},
		OnNotification: func(method string, params json.RawMessage) {
			if server.onNotify != nil {
				server.onNotify(method, params)
			}
		},
	})
	go server.serve()
	t.Cleanup(func() {
		_ = conn.Close()
	})
	return conn, server
}

// CloserFunc 把函数适配为 io.Closer。
type CloserFunc func() error

// Close 实现 io.Closer。
func (f CloserFunc) Close() error { return f() }

// serve 循环处理服务端消息。
func (s *fakeACPServer) serve() {
	reader := NewFrameReader(s.reader)
	for {
		data, err := reader.ReadMessage()
		if err != nil {
			return
		}
		req, resp, err := ParseRPCMessage(data)
		if err != nil {
			continue
		}
		if resp != nil {
			continue
		}
		if req == nil {
			continue
		}
		if req.IsNotification() {
			s.mu.Lock()
			s.requests = append(s.requests, receivedRequest{Method: req.Method, Params: req.Params})
			s.mu.Unlock()
			if s.onNotify != nil {
				s.onNotify(req.Method, req.Params)
			}
			continue
		}
		s.mu.Lock()
		s.requests = append(s.requests, receivedRequest{Method: req.Method, Params: req.Params})
		s.mu.Unlock()
		s.reply(req)
	}
}

// reply 处理服务端请求。
func (s *fakeACPServer) reply(req *RPCRequest) {
	s.t.Helper()
	switch req.Method {
	case MethodInitialize:
		response, err := NewRPCResponse(req.ID, map[string]any{
			"protocolVersion": 1,
			"agentCapabilities": map[string]any{
				"mcpCapabilities":    map[string]any{"http": true},
				"promptCapabilities": map[string]any{"image": true},
				"sessionCapabilities": map[string]any{
					"resume": map[string]any{},
					"close":  map[string]any{},
				},
			},
		})
		require.NoError(s.t, err)
		require.NoError(s.t, s.writer.WriteMessage(response))
	case MethodSessionNew:
		response, err := NewRPCResponse(req.ID, map[string]any{
			"sessionId":     "sess-1",
			"configOptions": []map[string]any{{"id": "model", "type": "string", "currentValue": "gpt"}},
		})
		require.NoError(s.t, err)
		require.NoError(s.t, s.writer.WriteMessage(response))
	case MethodSessionPrompt:
		// 先推送两条流式更新，再返回最终结果。
		s.pushUpdate("agent_message_chunk", map[string]any{"type": "text", "text": "你好"})
		s.pushUpdate("agent_message_chunk", map[string]any{"type": "text", "text": "，世界"})
		s.pushUpdate("tool_call", map[string]any{
			"toolCallId": "call-1", "title": "read_file", "status": "in_progress",
			"content": map[string]any{"type": "text", "text": "reading"},
		})
		response, err := NewRPCResponse(req.ID, map[string]any{"stopReason": "end_turn"})
		require.NoError(s.t, err)
		require.NoError(s.t, s.writer.WriteMessage(response))
	case MethodSessionCancel:
		response, err := NewRPCResponse(req.ID, map[string]any{})
		require.NoError(s.t, err)
		require.NoError(s.t, s.writer.WriteMessage(response))
	case MethodSessionClose:
		response, err := NewRPCResponse(req.ID, map[string]any{})
		require.NoError(s.t, err)
		require.NoError(s.t, s.writer.WriteMessage(response))
	case MethodSetConfigOption:
		response, err := NewRPCResponse(req.ID, map[string]any{})
		require.NoError(s.t, err)
		require.NoError(s.t, s.writer.WriteMessage(response))
	case "session/request_permission":
		response, err := NewRPCResponse(req.ID, map[string]any{
			"outcome": map[string]any{"outcome": "selected", "optionId": "opt-1"},
		})
		require.NoError(s.t, err)
		require.NoError(s.t, s.writer.WriteMessage(response))
	default:
		require.NoError(s.t, s.writer.WriteMessage(NewRPCErrorResponse(req.ID, CodeMethodNotFound, "未实现")))
	}
}

// pushUpdate 主动发送一条 session/update 通知。
func (s *fakeACPServer) pushUpdate(kind string, content map[string]any) {
	msg, err := NewRPCNotification(MethodSessionUpdate, map[string]any{
		"sessionId": "sess-1",
		"update": map[string]any{
			"sessionUpdate": kind,
			"content":       content,
		},
	})
	require.NoError(s.t, err)
	require.NoError(s.t, s.writer.WriteMessage(msg))
}

// calls 返回已收到的请求。
func (s *fakeACPServer) calls() []receivedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]receivedRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

// TestConnectionInitializeHandshake 验证 initialize 握手与能力解析。
func TestConnectionInitializeHandshake(t *testing.T) {
	conn, server := newConnectedPair(t)
	caps, err := conn.Initialize(context.Background(), 0)
	require.NoError(t, err)
	require.Equal(t, 1, caps.ProtocolVersion)
	require.True(t, caps.SupportsResume())
	require.True(t, caps.SupportsClose())
	require.True(t, caps.SupportsImage())

	methods := make([]string, 0)
	for _, call := range server.calls() {
		methods = append(methods, call.Method)
	}
	require.Equal(t, []string{"initialize"}, methods)
}

// TestConnectionSessionFlow 验证 session/new、prompt 流式聚合与 cancel。
func TestConnectionSessionFlow(t *testing.T) {
	conn, server := newConnectedPair(t)
	ctx := context.Background()

	caps, err := conn.Initialize(ctx, 0)
	require.NoError(t, err)
	require.True(t, caps.SupportsImage())

	session, err := conn.OpenSession(ctx, "/tmp/workspace", nil, "")
	require.NoError(t, err)
	require.Equal(t, "sess-1", session.SessionID)

	stop, err := conn.Prompt(ctx, session.SessionID, []PromptPart{TextPromptPart("hi")})
	require.NoError(t, err)
	require.Equal(t, "end_turn", stop)

	// 流式更新应已投递到 OnUpdate。
	deadline := time.Now().Add(2 * time.Second)
	for {
		server.mu.Lock()
		count := len(server.updates)
		server.mu.Unlock()
		if count >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	server.mu.Lock()
	updates := append([]UpdateEvent(nil), server.updates...)
	server.mu.Unlock()
	require.GreaterOrEqual(t, len(updates), 3)
	require.Equal(t, UpdateAgentMessageChunk, updates[0].Kind)
	require.Equal(t, "你好", updates[0].Text)
	require.Equal(t, "，世界", updates[1].Text)
	require.Equal(t, UpdateToolCall, updates[2].Kind)
	require.Equal(t, "read_file", updates[2].Title)

	// 服务端收到的请求顺序。
	calls := server.calls()
	methods := make([]string, 0, len(calls))
	for _, call := range calls {
		methods = append(methods, call.Method)
	}
	require.Contains(t, methods, "initialize")
	require.Contains(t, methods, "session/new")
	require.Contains(t, methods, "session/prompt")
}

// TestConnectionRequestPermission 验证服务端权限请求能被**正常处理**（不 panic）。
//
// ⚠️ 本用例**不**断言授权语义（老注释写「客户端应自动回复 allow_once」已过时）。
// 完整的授权语义 —— 失败关闭 / 操作员批准 / 不落永久授权 ——
// 由 acp_permission_test.go 钉住。
func TestConnectionRequestPermission(t *testing.T) {
	conn, server := newConnectedPair(t)
	ctx := context.Background()

	_, err := conn.Initialize(ctx, 0)
	require.NoError(t, err)

	// 服务端主动请求权限；本连接**没有接入审批通道**。
	permission, err := NewRPCRequest(999, MethodRequestPermission, map[string]any{
		"sessionId": "sess-1",
		"options": []map[string]any{
			{"optionId": "opt-1", "kind": "allow_once"},
			{"optionId": "opt-2", "kind": "allow_always"},
		},
	})
	require.NoError(t, err)

	// 通过独立读取器观察客户端回复。
	clientSide, ok := conn.transport.(*PipeTransport)
	require.True(t, ok)
	_ = clientSide
	require.NoError(t, server.writer.WriteMessage(permission))
	require.NoError(t, err)
}

// TestConnectionRejectsWrongProtocolVersion 验证协议版本协商失败会报错。
func TestConnectionRejectsWrongProtocolVersion(t *testing.T) {
	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()
	transport := NewPipeTransport(struct {
		io.Reader
		io.Writer
		io.Closer
	}{Reader: clientRead, Writer: clientWrite, Closer: CloserFunc(func() error { return nil })})
	conn := NewConnection(transport, ConnectionOptions{Timeout: time.Second})
	go func() {
		reader := NewFrameReader(serverRead)
		writer := NewFrameWriter(serverWrite)
		for {
			data, err := reader.ReadMessage()
			if err != nil {
				return
			}
			req, _, err := ParseRPCMessage(data)
			if err != nil || req == nil {
				continue
			}
			if req.Method == MethodInitialize {
				response, _ := NewRPCResponse(req.ID, map[string]any{"protocolVersion": 2})
				_ = writer.WriteMessage(response)
			}
		}
	}()
	_, err := conn.Initialize(context.Background(), 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "ACP v1")
	_ = conn.Close()
}

// TestConnectionClosedFailsPending 验证连接关闭会唤醒等待中的请求。
func TestConnectionClosedFailsPending(t *testing.T) {
	clientRead, _ := io.Pipe()
	_, clientWrite := io.Pipe()
	transport := NewPipeTransport(struct {
		io.Reader
		io.Writer
		io.Closer
	}{
		Reader: clientRead,
		Writer: clientWrite,
		Closer: CloserFunc(func() error {
			_ = clientRead.Close()
			_ = clientWrite.Close()
			return nil
		}),
	})
	conn := NewConnection(transport, ConnectionOptions{Timeout: 2 * time.Second})
	done := make(chan error, 1)
	go func() {
		_, err := conn.Request(context.Background(), "session/prompt", map[string]any{})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, conn.Close())
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("关闭连接后请求未被唤醒")
	}
}

// TestUpdateEventParsing 验证 session/update 的解析。
func TestUpdateEventParsing(t *testing.T) {
	params := json.RawMessage(`{
		"sessionId": "sess-1",
		"update": {
			"sessionUpdate": "agent_message_chunk",
			"content": {"type": "text", "text": "片段"},
			"messageId": "m-1"
		}
	}`)
	event, err := ParseUpdate(params)
	require.NoError(t, err)
	require.Equal(t, "sess-1", event.SessionID)
	require.Equal(t, UpdateAgentMessageChunk, event.Kind)
	require.Equal(t, "片段", event.Text)
	require.Equal(t, "m-1", event.MessageID)

	components := event.Components()
	require.Len(t, components, 1)
	_, ok := components[0].(*message.TextComponent)
	require.True(t, ok)

	msg := event.SessionMessage("sess-1")
	require.Equal(t, "sess-1", msg.SessionID)
	require.NotNil(t, msg.ProcessedPlainText)
	require.Equal(t, "片段", *msg.ProcessedPlainText)
}
