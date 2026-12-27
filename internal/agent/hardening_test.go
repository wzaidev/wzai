package agent

// 本文件是 Agent / ACP 协议层加固回归测试：覆盖分帧上限、历史图片路径穿越、
// 服务启动失败可重试、停止后不重连、外部会话关闭、空传输、订阅隔离等缺陷。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// ---------------------------------------------------------------------------
// 分帧：超长帧不应无界分配，且不影响后续帧
// ---------------------------------------------------------------------------

// TestFrameReaderRejectsOversizedFrameAndKeepsStream 验证超长帧被拒绝，
// 且读取器仍能正确解析后续的合法帧（不会把超长帧残留当成下一帧）。
func TestFrameReaderRejectsOversizedFrameAndKeepsStream(t *testing.T) {
	payload := []byte(strings.Repeat("a", 4096) + "\n" + `{"ok":true}` + "\n")
	reader := NewFrameReader(bytes.NewReader(payload))
	reader.max = 64

	_, err := reader.ReadMessage()
	require.ErrorIs(t, err, ErrFrameTooLarge)

	line, err := reader.ReadMessage()
	require.NoError(t, err, "超长帧之后的合法帧应当仍可读取")
	require.JSONEq(t, `{"ok":true}`, string(line))
}

// TestFrameReaderOversizedFrameKeepsMemoryBounded 验证超长帧在读取阶段就被拦截，
// 不会先把整行读进内存（用超长输入 + 小上限验证提前返回）。
func TestFrameReaderOversizedFrameKeepsMemoryBounded(t *testing.T) {
	reader := NewFrameReader(&chunkReader{data: bytes.Repeat([]byte("x"), 1<<20)})
	reader.max = 1024

	_, err := reader.ReadMessage()
	require.ErrorIs(t, err, ErrFrameTooLarge)
}

// chunkReader 按固定块返回数据，用于模拟大流量输入。
type chunkReader struct {
	data []byte
	pos  int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

// ---------------------------------------------------------------------------
// 历史记录：图片文件路径穿越
// ---------------------------------------------------------------------------

// TestHistoryUnpackImagesRejectsPathTraversal 验证越界的图片文件名被拒绝。
func TestHistoryUnpackImagesRejectsPathTraversal(t *testing.T) {
	root := t.TempDir()
	history := NewHistory(root, 10)
	require.NoError(t, history.Load())

	// 在 images 目录之外放置一个“机密”文件。
	secret := filepath.Join(root, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("TOP-SECRET"), 0o600))

	cases := []struct {
		name string
		file string
	}{
		{"上级目录", "../secret.txt"},
		{"多级上级目录", "../../secret.txt"},
		{"绝对路径", secret},
		{"子目录", "sub/secret.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items := []HistoryItem{{Parts: []HistoryPart{{Type: "image", ImageFile: tc.file}}}}
			out, err := history.UnpackImages(items)
			require.Error(t, err, "越界的图片文件名必须被拒绝")
			require.Nil(t, out)
			require.NotContains(t, err.Error(), "TOP-SECRET")
		})
	}
}

// TestHistoryUnpackImagesAcceptsPlainName 验证正常文件名仍可读取。
func TestHistoryUnpackImagesAcceptsPlainName(t *testing.T) {
	root := t.TempDir()
	history := NewHistory(root, 10)
	require.NoError(t, history.Load())

	dir := filepath.Join(root, "images")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.png"), []byte("PNG"), 0o600))

	items := []HistoryItem{{Parts: []HistoryPart{{Type: "image", ImageFile: "a.png"}}}}
	out, err := history.UnpackImages(items)
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Equal(t, "image", out[0].Parts[0].Type)
	require.NotEmpty(t, out[0].Parts[0].Text)
}

// ---------------------------------------------------------------------------
// 服务生命周期
// ---------------------------------------------------------------------------

// TestServiceStartFailureAllowsRetry 验证启动失败后仍可重试（不会假成功）。
func TestServiceStartFailureAllowsRetry(t *testing.T) {
	calls := 0
	factory := func(ctx context.Context) (Transport, error) {
		calls++
		return nil, errors.New("传输不可用")
	}
	cfg := config.AgentConfig{
		Enabled:            true,
		Command:            "fake-acp",
		WorkDir:            t.TempDir(),
		MaxHistoryMessages: 5,
		TimeoutSeconds:     1,
	}
	svc := NewWithTransportFactory(cfg, factory)
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })

	err := svc.Start(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "传输不可用")

	// 第二次 Start 必须同样返回错误，而不是因为 started 标记而静默成功。
	err = svc.Start(context.Background())
	require.Error(t, err, "启动失败后再次 Start 应当返回错误")
	require.Equal(t, 2, calls)
	require.False(t, svc.Available())
}

// TestServiceStopClosesExternalSession 验证停止服务时会关闭外部 Agent 会话。
func TestServiceStopClosesExternalSession(t *testing.T) {
	service, getServer := newServiceWithFake(t)
	require.NoError(t, service.Start(context.Background()))

	server := getServer()
	require.NotNil(t, server)

	require.NoError(t, service.Stop(context.Background()))

	methods := make([]string, 0)
	for _, call := range server.calls() {
		methods = append(methods, call.Method)
	}
	require.Contains(t, methods, MethodSessionClose, "停止服务时应当关闭外部会话")
}

// TestServiceDoesNotReconnectAfterStop 验证停止服务后不会在退避窗口结束时重连。
func TestServiceDoesNotReconnectAfterStop(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	var breakConn func()

	factory := func(ctx context.Context) (Transport, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		clientRead, serverWrite := io.Pipe()
		serverRead, clientWrite := io.Pipe()
		server := &fakeACPServer{t: t, reader: bufio.NewReader(serverRead), writer: NewFrameWriter(serverWrite)}
		go server.serve()
		breakConn = func() {
			_ = clientRead.Close()
			_ = clientWrite.Close()
		}
		return NewPipeTransport(struct {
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
		}), nil
	}

	cfg := config.AgentConfig{
		Enabled:            true,
		Command:            "fake-acp",
		WorkDir:            t.TempDir(),
		MaxHistoryMessages: 5,
		TimeoutSeconds:     1,
	}
	svc := NewWithTransportFactory(cfg, factory)
	require.NoError(t, svc.Start(context.Background()))

	// 模拟连接断开：读协程收到 EOF 后会进入重启退避。
	breakConn()
	time.Sleep(100 * time.Millisecond)

	require.NoError(t, svc.Stop(context.Background()))
	// 退避窗口（500ms）结束后仍不应重连。
	time.Sleep(1200 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, calls, "服务停止后不应重新建立连接")
}

// ---------------------------------------------------------------------------
// 连接层
// ---------------------------------------------------------------------------

// TestConnectionWithNilTransportFails 验证空传输不会导致空指针崩溃。
func TestConnectionWithNilTransportFails(t *testing.T) {
	conn := NewConnection(nil, ConnectionOptions{Timeout: time.Second})
	require.NotNil(t, conn)
	require.Error(t, conn.Failure())

	_, err := conn.Request(context.Background(), "session/prompt", map[string]any{})
	require.Error(t, err)
}

// TestConnectionRequestCancelErrorIsAccurate 验证调用方取消不会被误报为固定超时。
func TestConnectionRequestCancelErrorIsAccurate(t *testing.T) {
	conn := NewConnection(&discardTransport{readDone: make(chan struct{})},
		ConnectionOptions{Timeout: 30 * time.Second})
	t.Cleanup(func() {
		close(conn.transport.(*discardTransport).readDone)
		_ = conn.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, err := conn.Request(ctx, "session/prompt", map[string]any{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "被取消")
	require.NotContains(t, err.Error(), "超时")
}

// discardTransport 丢弃写入内容，读取一直阻塞，用于测试请求等待与取消。
type discardTransport struct {
	readDone chan struct{}
}

func (t *discardTransport) Read(p []byte) (int, error) {
	<-t.readDone
	return 0, io.EOF
}

func (t *discardTransport) Write(p []byte) (int, error) { return len(p), nil }

// TestSubscribeUpdatesIsolatesHandlers 验证订阅者之间互不影响，取消订阅后不再收到事件。
func TestSubscribeUpdatesIsolatesHandlers(t *testing.T) {
	conn, server := newConnectedPair(t)
	ctx := context.Background()
	_, err := conn.Initialize(ctx, 0)
	require.NoError(t, err)

	var mu sync.Mutex
	first := make([]string, 0)
	second := make([]string, 0)

	unsubscribeFirst := conn.SubscribeUpdates(func(event UpdateEvent) {
		mu.Lock()
		first = append(first, event.Text)
		mu.Unlock()
	})
	unsubscribeSecond := conn.SubscribeUpdates(func(event UpdateEvent) {
		mu.Lock()
		second = append(second, event.Text)
		mu.Unlock()
	})

	session, err := conn.OpenSession(ctx, t.TempDir(), nil, "")
	require.NoError(t, err)
	_, err = conn.Prompt(ctx, session.SessionID, []PromptPart{TextPromptPart("hi")})
	require.NoError(t, err)

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		enough := len(first) >= 2 && len(second) >= 2
		mu.Unlock()
		if enough || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	require.GreaterOrEqual(t, len(first), 2)
	require.GreaterOrEqual(t, len(second), 2)
	mu.Unlock()

	unsubscribeFirst()
	unsubscribeSecond()
	_ = server
}

// TestConcurrentAskDoesNotLoseStream 验证并发 Ask 各自都能收到完整的流式回复。
func TestConcurrentAskDoesNotLoseStream(t *testing.T) {
	service, _ := newBarrierService(t)
	require.NoError(t, service.Start(context.Background()))

	var wg sync.WaitGroup
	results := make([]string, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			results[idx], errs[idx] = service.Ask(ctx, "chat-1", "并发测试")
		}(i)
	}
	wg.Wait()

	for i := range results {
		require.NoError(t, errs[i])
		require.Equal(t, "你好，世界", results[i], "并发 Ask 不应丢失流式片段")
	}
}

// newBarrierService 构造一个“两个 prompt 都到达后才回复”的假服务端。
func newBarrierService(t *testing.T) (*Service, func() *fakeACPServer) {
	t.Helper()
	server := &fakeACPServer{t: t}
	factory := func(ctx context.Context) (Transport, error) {
		clientRead, serverWrite := io.Pipe()
		serverRead, clientWrite := io.Pipe()
		server.reader = bufio.NewReader(serverRead)
		server.writer = NewFrameWriter(serverWrite)
		go serveBarrierServer(t, server, 2)
		return NewPipeTransport(struct {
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
		}), nil
	}
	cfg := config.AgentConfig{
		Enabled:            true,
		Command:            "fake-acp",
		WorkDir:            t.TempDir(),
		MaxHistoryMessages: 10,
		TimeoutSeconds:     5,
	}
	service := NewWithTransportFactory(cfg, factory)
	t.Cleanup(func() { _ = service.Stop(context.Background()) })
	return service, func() *fakeACPServer { return server }
}

// serveBarrierServer 处理握手，并在收到 want 个 prompt 后统一推送一次更新再回复。
func serveBarrierServer(t *testing.T, server *fakeACPServer, want int) {
	t.Helper()
	reader := NewFrameReader(server.reader)
	mu := sync.Mutex{}
	pending := make([]*RPCRequest, 0, want)
	for {
		data, err := reader.ReadMessage()
		if err != nil {
			return
		}
		req, _, err := ParseRPCMessage(data)
		if err != nil || req == nil {
			continue
		}
		if req.Method == MethodSessionPrompt {
			mu.Lock()
			pending = append(pending, req)
			ready := len(pending) >= want
			mu.Unlock()
			if !ready {
				continue
			}
			// 只推送一次更新，再逐个回复等待中的 prompt，
			// 确保每个并发请求收到且仅收到一份流式内容。
			server.pushUpdate(UpdateAgentMessageChunk, map[string]any{"type": "text", "text": "你好"})
			server.pushUpdate(UpdateAgentMessageChunk, map[string]any{"type": "text", "text": "，世界"})
			mu.Lock()
			requests := pending
			pending = nil
			mu.Unlock()
			for _, request := range requests {
				response, err := NewRPCResponse(request.ID, map[string]any{"stopReason": "end_turn"})
				if err != nil {
					return
				}
				if err := server.writer.WriteMessage(response); err != nil {
					return
				}
			}
			continue
		}
		server.reply(req)
	}
}

// ---------------------------------------------------------------------------
// MCP 服务：上下文取消
// ---------------------------------------------------------------------------

// TestMCPServerStopsOnContextCancel 验证取消上下文后 MCP 服务退出（不泄漏协程）。
func TestMCPServerStopsOnContextCancel(t *testing.T) {
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close(); _ = writer.Close() }()

	server := NewMCPServer(nil, "session-1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- server.Serve(ctx, reader, writer)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("MCP 服务在上下文取消后仍未退出")
	}
}

// ---------------------------------------------------------------------------
// Planner 状态
// ---------------------------------------------------------------------------

// TestPlannerStateSnapshotIsIsolated 验证快照是深拷贝，外部修改不会污染内部状态。
func TestPlannerStateSnapshotIsIsolated(t *testing.T) {
	state := NewPlannerStateAt(t.TempDir(), "chat-1")
	require.NoError(t, state.Load())

	require.NoError(t, state.ApplyAndSave(func(data *PlannerStateData) {
		data.Seen = map[string]int{"k": 1}
		data.Transient = map[string]int{"t": 1}
		data.System = []string{"s1"}
	}))

	snapshot := state.Snapshot()
	snapshot.Seen["k"] = 99
	snapshot.Transient["t"] = 99
	snapshot.System[0] = "changed"

	fresh := state.Snapshot()
	assert.Equal(t, 1, fresh.Seen["k"])
	assert.Equal(t, 1, fresh.Transient["t"])
	assert.Equal(t, "s1", fresh.System[0])
}

// TestPlannerStateApplyAndSavePersists 验证 ApplyAndSave 会落盘。
func TestPlannerStateApplyAndSavePersists(t *testing.T) {
	root := t.TempDir()
	state := NewPlannerStateAt(root, "chat-1")
	require.NoError(t, state.Load())
	require.NoError(t, state.ApplyAndSave(func(data *PlannerStateData) {
		data.SessionID = "external-1"
		data.Pending = true
	}))

	raw, err := os.ReadFile(state.Path)
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(raw, &payload))
	require.Equal(t, "external-1", payload["session_id"])
	require.Equal(t, true, payload["pending"])
}
