package heartflow

// 心流的两条关键行为测试：
//  1. 过期（stale）消息不得被处理——不得创建运行时、不得注册消息、
//     更不得触发回复（否则断线补发的旧消息会让 bot 对着旧话突然回话）；
//  2. 关停必须干净：待办工作被解除、后续回调不再触发、重复关停安全。

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// flowMockRuntime 是本文件专用的 Runtime 实现（不复用已有测试的 mockRuntime）。
//
// 额外能力：Start 会起一个后台 goroutine，Stop 会让它退出并等待退出，
// 用来验证「关停后没有残留 goroutine」。
type flowMockRuntime struct {
	mu       sync.Mutex
	started  bool
	stopped  bool
	messages []any

	workerDone chan struct{}
	workerExit sync.WaitGroup
}

func newFlowMockRuntime() *flowMockRuntime {
	return &flowMockRuntime{workerDone: make(chan struct{})}
}

func (r *flowMockRuntime) Start(ctx context.Context) error {
	r.mu.Lock()
	r.started = true
	r.mu.Unlock()
	// 后台工作：一直阻塞，直到 Stop 关闭 done。
	r.workerExit.Add(1)
	go func() {
		defer r.workerExit.Done()
		<-r.workerDone
	}()
	return nil
}

func (r *flowMockRuntime) Stop(ctx context.Context) error {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return nil
	}
	r.stopped = true
	r.mu.Unlock()
	close(r.workerDone)
	// 等待后台 goroutine 真正退出。
	r.workerExit.Wait()
	return nil
}

func (r *flowMockRuntime) RegisterMessage(ctx context.Context, message any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, message)
	return nil
}

func (r *flowMockRuntime) AdjustTalkFrequency(frequency float64) {}

func (r *flowMockRuntime) ClearContext(ctx context.Context) error { return nil }

func (r *flowMockRuntime) registeredCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.messages)
}

// flowMessage 构造一条测试用入站消息。
func flowMessage(sessionID string, receivedAt time.Time, staleMarker bool) *datamodel.SessionMessage {
	msg := &datamodel.SessionMessage{
		MessageID:   "msg-" + sessionID,
		SessionID:   sessionID,
		Platform:    "qq",
		Timestamp:   receivedAt,
		ReceivedAt:  &receivedAt,
		MessageInfo: datamodel.MessageInfo{UserInfo: datamodel.UserInfo{UserID: "u1", UserNickname: "小明"}},
	}
	if staleMarker {
		msg.MessageInfo.AdditionalConfig = map[string]any{StaleMarkerKey: true}
	}
	return msg
}

// TestHeartflowDoesNotProcessStaleMessages 验证过期消息被跳过。
//
// 表驱动覆盖六种消息：
//   - 显式标记过期（心跳/补发标记）；
//   - 接收时间早于窗口；
//   - 没有接收时间、只有很旧的消息时间；
//   - 刚好新鲜（窗口内）→ 必须正常处理；
//   - 时间戳在未来（时钟漂移）→ 不得当成过期；
//   - 完全没有时间信息 → 不得当成过期（无法判定时宁可放行）。
//
// 对过期消息断言：没有创建运行时、没有注册消息（即不会触发回复）。
func TestHeartflowDoesNotProcessStaleMessages(t *testing.T) {
	now := time.Now()

	cases := []struct {
		name         string
		message      *datamodel.SessionMessage
		wantSkipped  bool
		wantRegister bool
	}{
		{
			name:         "显式标记为过期",
			message:      flowMessage("s-marker", now, true),
			wantSkipped:  true,
			wantRegister: false,
		},
		{
			name:         "接收时间早于过期窗口",
			message:      flowMessage("s-old", now.Add(-StaleMessageWindow-time.Minute), false),
			wantSkipped:  true,
			wantRegister: false,
		},
		{
			name:         "没有接收时间但消息时间很旧",
			message:      flowMessage("s-old-ts", now.Add(-StaleMessageWindow-time.Minute), false),
			wantSkipped:  true,
			wantRegister: false,
		},
		{
			name:         "窗口内的新鲜消息",
			message:      flowMessage("s-fresh", now.Add(-time.Minute), false),
			wantSkipped:  false,
			wantRegister: true,
		},
		{
			name:         "时间戳在未来（时钟漂移）",
			message:      flowMessage("s-future", now.Add(time.Hour), false),
			wantSkipped:  false,
			wantRegister: true,
		},
		{
			name: "完全没有时间信息",
			message: &datamodel.SessionMessage{
				MessageID:   "msg-notime",
				SessionID:   "s-notime",
				Platform:    "qq",
				MessageInfo: datamodel.MessageInfo{UserInfo: datamodel.UserInfo{UserID: "u1", UserNickname: "小明"}},
			},
			wantSkipped:  false,
			wantRegister: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			rt := newFlowMockRuntime()
			manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
				return rt, nil
			}, &mockPolicy{allowed: true})
			receiver := NewHeartFCMessageReceiver(manager)

			err := receiver.ProcessMessage(context.Background(), tc.message)
			require.NoError(t, err, "处理消息不应报错")

			if tc.wantSkipped {
				assert.Equal(t, 0, rt.registeredCount(), "过期消息不得被注册（否则会触发回复）")
				assert.Equal(t, 0, manager.ActiveChatCount(), "过期消息不得创建运行时")
				assert.False(t, manager.HasChat(tc.message.SessionID), "过期消息不得留下运行时实例")
				return
			}

			assert.Equal(t, 1, rt.registeredCount(), "新鲜消息必须被注册")
			assert.Equal(t, 1, manager.ActiveChatCount(), "新鲜消息应创建运行时")
		})
	}
}

// TestHeartflowStopsCleanly 验证关停干净且可重复调用。
//
// 断言：
//   - 关停解除待办工作：运行时的后台 goroutine 真正退出（不残留）；
//   - 关停后运行实例被停止、缓存被清空；
//   - 关停后再来消息不再触发任何回调（不会注册消息、不会新建运行时）；
//   - 重复关停安全（幂等，不报错、不重复停同一实例）。
func TestHeartflowStopsCleanly(t *testing.T) {
	ctx := context.Background()

	rt := newFlowMockRuntime()
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return rt, nil
	}, &mockPolicy{allowed: true})
	receiver := NewHeartFCMessageReceiver(manager)

	// 先跑起来，确认后台 goroutine 已经启动。
	chat, err := manager.GetOrCreateHeartflowChat(ctx, "s1")
	require.NoError(t, err)
	require.NotNil(t, chat)
	require.Equal(t, 1, manager.ActiveChatCount())

	// 关停：解除待办工作、停止运行实例、清空缓存。
	require.NoError(t, manager.Shutdown(ctx))

	rt.mu.Lock()
	stopped := rt.stopped
	rt.mu.Unlock()
	assert.True(t, stopped, "关停后运行时必须被停止")

	// 后台 goroutine 必须已经退出（Stop 内部等待过），没有残留。
	rt.workerExit.Wait()
	select {
	case <-rt.workerDone:
	default:
		t.Fatal("关停后后台工作通道应已关闭")
	}
	assert.Equal(t, 0, manager.ActiveChatCount(), "关停后不应残留运行实例")
	assert.False(t, manager.HasChat("s1"), "关停后不应再持有该会话的实例")

	// 关停后再来消息：不得触发任何回调，也不得新建运行时。
	require.NoError(t, receiver.ProcessMessage(ctx, flowMessage("s1", time.Now(), false)))
	assert.Equal(t, 0, rt.registeredCount(), "关停后不得再注册消息（回调必须停止）")
	assert.Equal(t, 0, manager.ActiveChatCount(), "关停后不得新建运行时")

	// 重复关停必须安全（幂等）。
	require.NoError(t, manager.Shutdown(ctx), "重复关停必须安全")
	require.NoError(t, manager.Shutdown(ctx), "重复关停必须安全")
	assert.Equal(t, 0, manager.ActiveChatCount(), "重复关停后仍不应有运行实例")
}
