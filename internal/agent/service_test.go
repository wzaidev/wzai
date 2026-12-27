// 本文件验证 Service 的生命周期与 Ask 流程（使用内存管道，不启动真实进程）。
package agent

import (
	"bufio"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// newServiceWithFake 构造一个连接内存假服务端的 Agent 服务。
func newServiceWithFake(t *testing.T) (*Service, func() *fakeACPServer) {
	t.Helper()
	var server *fakeACPServer
	factory := func(ctx context.Context) (Transport, error) {
		clientRead, serverWrite := io.Pipe()
		serverRead, clientWrite := io.Pipe()
		server = &fakeACPServer{
			t:      t,
			reader: bufio.NewReader(serverRead),
			writer: NewFrameWriter(serverWrite),
		}
		go server.serve()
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
		TimeoutSeconds:     3,
	}
	service := NewWithTransportFactory(cfg, factory)
	t.Cleanup(func() {
		_ = service.Stop(context.Background())
	})
	return service, func() *fakeACPServer { return server }
}

// TestServiceLifecycleAndAsk 验证启动、握手、会话打开与流式回复聚合。
func TestServiceLifecycleAndAsk(t *testing.T) {
	service, getServer := newServiceWithFake(t)
	require.False(t, service.Available())

	require.NoError(t, service.Start(context.Background()))
	require.True(t, service.Available())
	require.Equal(t, "acp", service.State()["backend"])

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	reply, err := service.Ask(ctx, "chat-1", "你好")
	require.NoError(t, err)
	require.Equal(t, "你好，世界", reply)

	// 服务端应收到握手、会话创建与 prompt。
	server := getServer()
	require.NotNil(t, server)
	methods := make([]string, 0)
	for _, call := range server.calls() {
		methods = append(methods, call.Method)
	}
	require.Contains(t, methods, "initialize")
	require.Contains(t, methods, "session/new")
	require.Contains(t, methods, "session/prompt")

	// 流式更新写入执行记录。
	require.Greater(t, service.History().Len(), 0)

	require.NoError(t, service.Stop(context.Background()))
	require.False(t, service.Available())
}

// TestServiceAskRequiresStart 验证未启动时拒绝请求。
func TestServiceAskRequiresStart(t *testing.T) {
	service, _ := newServiceWithFake(t)
	_, err := service.Ask(context.Background(), "chat-1", "hi")
	require.Error(t, err)
	require.Contains(t, err.Error(), "未启动")
}

// TestServiceDisabledCannotStart 验证未启用时 Start 报错。
func TestServiceDisabledCannotStart(t *testing.T) {
	cfg := config.AgentConfig{Enabled: false, TimeoutSeconds: 1}
	service := New(cfg)
	require.Error(t, service.Start(context.Background()))
	require.False(t, service.Available())
}

// TestServiceEnqueueRelay 验证传话入队写入执行记录。
func TestServiceEnqueueRelay(t *testing.T) {
	service, _ := newServiceWithFake(t)
	record := service.EnqueueRelay("来自聊天")
	require.NotEmpty(t, record.ID)
	require.Equal(t, "user", record.Kind)
	require.Greater(t, service.History().Len(), 0)
}
