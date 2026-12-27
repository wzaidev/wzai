// 传输层（长度前缀帧）与 RPC 连接的单元测试：基于 net.Pipe 的全双工验证。
package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestConnFrameRoundTrip 验证 4 字节大端长度前缀帧的写入与读取。
func TestConnFrameRoundTrip(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	sender := NewConn(client)
	receiver := NewConn(server)

	payloads := [][]byte{
		[]byte(`{"hello":"world"}`),
		bytes.Repeat([]byte{0x00, 0xFF}, 1024), // 含二进制内容
		[]byte(""),
	}
	go func() {
		for _, p := range payloads {
			if err := sender.SendFrame(p); err != nil {
				return
			}
		}
	}()
	for _, expected := range payloads {
		got, err := receiver.RecvFrame()
		require.NoError(t, err)
		require.Equal(t, expected, got)
	}
}

// TestConnFramePartialReads 验证负载分多次到达时 RecvFrame 能完整拼接。
func TestConnFramePartialReads(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	receiver := NewConn(server)
	payload := []byte("0123456789")

	// 手工逐字节写入帧，模拟慢速对端。
	go func() {
		header := make([]byte, FrameHeaderSize)
		binary.BigEndian.PutUint32(header, uint32(len(payload)))
		for _, b := range header {
			_, _ = client.Write([]byte{b})
			time.Sleep(time.Millisecond)
		}
		for i := 0; i < len(payload); i += 3 {
			end := i + 3
			if end > len(payload) {
				end = len(payload)
			}
			_, _ = client.Write(payload[i:end])
			time.Sleep(time.Millisecond)
		}
	}()

	got, err := receiver.RecvFrame()
	require.NoError(t, err)
	require.Equal(t, payload, got)
}

// TestConnFrameLimits 验证超大帧被拒绝、对端关闭返回 EOF。
func TestConnFrameLimits(t *testing.T) {
	client, server := net.Pipe()

	sender := NewConn(client)
	receiver := NewConn(server)

	// 超过 16 MiB 上限的帧直接拒绝发送。
	err := sender.SendFrame(make([]byte, MaxFrameSize+1))
	require.Error(t, err)

	// 帧头声明超大负载时读取报错。
	go func() {
		header := make([]byte, FrameHeaderSize)
		binary.BigEndian.PutUint32(header, uint32(MaxFrameSize+1))
		_, _ = client.Write(header)
	}()
	_, err = receiver.RecvFrame()
	require.Error(t, err)
	_ = client.Close()

	// 对端关闭后 RecvFrame 返回 EOF。
	_, err = receiver.RecvFrame()
	require.True(t, err == io.EOF || err == io.ErrUnexpectedEOF, "期望 EOF，实际 %v", err)

	// Close 幂等。
	require.NoError(t, receiver.Close())
	require.NoError(t, receiver.Close())
	require.True(t, receiver.IsClosed())
}

// TestRPCConnRequestResponse 验证 Host 与 Runner 两侧经 net.Pipe 完成一次请求-响应。
func TestRPCConnRequestResponse(t *testing.T) {
	hostSide, runnerSide := net.Pipe()
	host := NewRPCConn(NewConn(hostSide), "host")
	runner := NewRPCConn(NewConn(runnerSide), "runner")
	defer host.Close()
	defer runner.Close()

	// Runner 侧注册处理方法：回显 payload。
	runner.RegisterMethod("plugin.echo", func(_ context.Context, env *Envelope) *Envelope {
		name, _ := env.Payload["name"].(string)
		return env.MakeResponse(map[string]any{"echo": name, "plugin_id": env.PluginID}, nil)
	})
	// 未注册方法返回错误信封。
	runner.RegisterMethod("plugin.fail", func(_ context.Context, env *Envelope) *Envelope {
		return env.MakeErrorResponse(CodeBadPayload, "故意失败", nil)
	})
	host.RegisterMethod("host.ping", func(_ context.Context, env *Envelope) *Envelope {
		return env.MakeResponse(map[string]any{"pong": true}, nil)
	})
	host.Start()
	runner.Start()

	ctx := context.Background()

	// 正常请求-响应。
	resp, err := host.Call(ctx, "plugin.echo", "github.example.demo", map[string]any{"name": "麦麦"}, 3000)
	require.NoError(t, err)
	require.Nil(t, resp.Error)
	require.Equal(t, "麦麦", resp.Payload["echo"])
	require.Equal(t, "github.example.demo", resp.Payload["plugin_id"])
	require.Equal(t, MessageResponse, resp.MessageType)

	// 业务错误响应转为 RPCError。
	_, err = host.Call(ctx, "plugin.fail", "github.example.demo", nil, 3000)
	var rpcErr *RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, CodeBadPayload, rpcErr.Code)

	// 未注册的方法返回 E_METHOD_NOT_ALLOWED。
	_, err = host.Call(ctx, "plugin.missing", "", nil, 3000)
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, CodeMethodNotAllowed, rpcErr.Code)

	// 反向：Runner 也可以调用 Host 方法（全双工）。
	resp, err = runner.Call(ctx, "host.ping", "", nil, 3000)
	require.NoError(t, err)
	require.Equal(t, true, resp.Payload["pong"])
}

// TestRPCConnTimeout 验证对端无响应时按超时返回 E_TIMEOUT。
func TestRPCConnTimeout(t *testing.T) {
	hostSide, runnerSide := net.Pipe()
	host := NewRPCConn(NewConn(hostSide), "host")
	runner := NewRPCConn(NewConn(runnerSide), "runner")
	defer host.Close()
	defer runner.Close()
	// Runner 注册该方法但故意不响应（返回 nil 时 Host 侧会收到 E_UNKNOWN
	// 错误响应，这里改为让 Runner 不注册任何处理并拦截请求）。
	// 直接用未注册方法 + Runner 侧吞掉请求无法实现：未注册方法会立即返回
	// E_METHOD_NOT_ALLOWED。因此这里让 Runner 侧注册处理器后阻塞住不回包。
	block := make(chan struct{})
	runner.RegisterMethod("plugin.slow", func(context.Context, *Envelope) *Envelope {
		<-block // 挂起处理器，不返回响应
		return nil
	})
	defer close(block)
	runner.Start()
	host.Start()

	ctx := context.Background()
	_, err := host.Call(ctx, "plugin.slow", "", nil, 50)
	var rpcErr *RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, CodeTimeout, rpcErr.Code)
}

// TestRPCConnBroadcast 验证广播单向下发且不等待响应。
func TestRPCConnBroadcast(t *testing.T) {
	hostSide, runnerSide := net.Pipe()
	host := NewRPCConn(NewConn(hostSide), "host")
	runner := NewRPCConn(NewConn(runnerSide), "runner")
	defer host.Close()
	defer runner.Close()

	var mu sync.Mutex
	received := map[string]any{}
	runner.RegisterMethod("plugin.emit_event", func(_ context.Context, env *Envelope) *Envelope {
		mu.Lock()
		received = env.Payload
		mu.Unlock()
		return env.MakeResponse(map[string]any{"ok": true}, nil) // 广播的响应会被忽略
	})
	host.Start()
	runner.Start()

	require.NoError(t, host.Notify("plugin.emit_event", "p", map[string]any{"event_type": "message"}))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return received["event_type"] == "message"
	}, 3*time.Second, 10*time.Millisecond)

	// 连接关闭后 Notify 静默忽略。
	host.Close()
	require.NoError(t, host.Notify("plugin.emit_event", "", nil))
}

// TestRPCConnPendingFailOnClose 验证对端断开后等待中的请求立即失败。
func TestRPCConnPendingFailOnClose(t *testing.T) {
	hostSide, runnerSide := net.Pipe()
	host := NewRPCConn(NewConn(hostSide), "host")
	runner := NewRPCConn(NewConn(runnerSide), "runner")
	runner.Start()
	host.Start()

	done := make(chan error, 1)
	go func() {
		_, err := host.Call(context.Background(), "plugin.never", "", nil, 30000)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond) // 等待请求发出
	runner.Close()                    // 模拟 Runner 崩溃

	select {
	case err := <-done:
		var rpcErr *RPCError
		require.ErrorAs(t, err, &rpcErr)
	case <-time.After(3 * time.Second):
		t.Fatal("对端关闭后请求应当在有限时间内失败")
	}
	host.Close()
}

// TestEnvelopeEncodeDecode 验证信封 JSON 编解码与缺省字段补齐。
func TestEnvelopeEncodeDecode(t *testing.T) {
	env := NewEnvelope(7, MessageRequest, "plugin.invoke_tool", "github.example.demo",
		map[string]any{"component_name": "search"})
	env.TimeoutMS = 1500
	data, err := EncodeEnvelope(env)
	require.NoError(t, err)
	require.Equal(t, ProtocolVersion, env.ProtocolVersion)

	decoded, err := DecodeEnvelope(data)
	require.NoError(t, err)
	require.Equal(t, int64(7), decoded.RequestID)
	require.Equal(t, MessageRequest, decoded.MessageType)
	require.Equal(t, "plugin.invoke_tool", decoded.Method)
	require.Equal(t, 1500, decoded.TimeoutMS)
	require.True(t, decoded.IsRequest())
	require.False(t, decoded.IsResponse())
	require.False(t, decoded.IsBroadcast())

	// 响应信封与错误明细往返。
	resp := env.MakeErrorResponse(CodeCapabilityDenied, "无权限", nil)
	data, err = EncodeEnvelope(resp)
	require.NoError(t, err)
	decoded, err = DecodeEnvelope(data)
	require.NoError(t, err)
	require.True(t, decoded.IsResponse())
	require.NotNil(t, decoded.Error)
	require.Equal(t, CodeCapabilityDenied, decoded.Error.Code)

	// 缺少 message_type 的负载拒绝解码。
	_, err = DecodeEnvelope([]byte(`{"protocol_version":"1.0.0"}`))
	require.Error(t, err)

	// 请求 ID 生成器从 1 开始单调递增，最小值钳位为 1。
	gen := NewRequestIDGenerator(0)
	require.Equal(t, int64(1), gen.Next())
	require.Equal(t, int64(2), gen.Next())
}

// TestShouldRecordCircuitFailure 验证熔断错误码筛选。
func TestShouldRecordCircuitFailure(t *testing.T) {
	require.True(t, ShouldRecordCircuitFailure(CodeTimeout))
	require.True(t, ShouldRecordCircuitFailure(CodePluginCrashed))
	require.False(t, ShouldRecordCircuitFailure(CodeCapabilityDenied))
	require.False(t, ShouldRecordCircuitFailure(CodeOK))
}
