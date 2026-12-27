package maisaka

// 「回复只发一次 / 会话关了就不发」这条规则**接到线上路径**之后的回归测试。
//
// 背景：`internal/chat/replyer` 里已经有一个被测试钉住的 `ReplyDispatcher`
// （同一条来源消息只回一次、会话关停后跳过）。
// 但它一开始**没有接进真正的发送路径** —— `ReasoningEngine.sendReply`
// 仍然是无条件直发，于是：
//   - 适配器重发 / 重连重放 / 回合重入 → 同一条消息被**重复回复**；
//   - 运行时关停后在途的回复任务 → 变成「僵尸回复」，
//     而且每次失败都打一条错误日志，形成错误风暴。
//
// 这个文件钉住的是**接线本身**：如果有人把 `sendReply` 改回直发，
// 这两个用例会立刻失败。

import (
	stdcontext "context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/db"
)

// openWiringTestDB 为线上接线测试建立隔离数据库。
// SetSender 会据此接入持久化去重；无库时虽能退回内存，但测不到跨重启语义。
func openWiringTestDB(t *testing.T) {
	t.Helper()
	_ = db.Close()
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "reply-wiring.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
}

// wiringSender 是一个只计数的发送器。
type wiringSender struct {
	mu    sync.Mutex
	sends []string
}

func (s *wiringSender) Send(
	_ stdcontext.Context, _ string, _ []message.Component, _ contracts.OutboundOptions,
) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sends = append(s.sends, "sent")
	return "1", nil
}

func (s *wiringSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sends)
}

// TestSendReplyDoesNotSendTwiceForTheSameMessage 验证线上发送路径的去重。
func TestSendReplyDoesNotSendTwiceForTheSameMessage(t *testing.T) {
	openWiringTestDB(t)
	rt := NewRuntime(RuntimeOptions{SessionID: "wire-s1", Platform: "test"})
	sender := &wiringSender{}
	rt.SetSender(sender)

	engine := &ReasoningEngine{runtime: rt}

	// 同一条来源消息投递三次 → 只应发出去一次。
	engine.sendReply("在的", replyIntent{QuoteTarget: "msg-1"})
	engine.sendReply("在的", replyIntent{QuoteTarget: "msg-1"})
	engine.sendReply("在的", replyIntent{QuoteTarget: "msg-1"})
	assert.Equal(t, 1, sender.count(), "同一条来源消息只应回复一次")

	// 不同的来源消息 → 各回一次。
	engine.sendReply("在的", replyIntent{QuoteTarget: "msg-2"})
	assert.Equal(t, 2, sender.count(), "不同来源消息应各自回复")

	// 没有来源消息 ID 时无法判定是否重复 → 保守地照发（宁可多回，不可漏回）。
	engine.sendReply("在的", replyIntent{})
	assert.Equal(t, 3, sender.count(), "缺少来源 ID 时不应被误判为重复")
}

// TestSendReplyIsSkippedAfterRuntimeStop 验证运行时关停后不再发回复。
func TestSendReplyIsSkippedAfterRuntimeStop(t *testing.T) {
	openWiringTestDB(t)
	rt := NewRuntime(RuntimeOptions{SessionID: "wire-s2", Platform: "test"})
	sender := &wiringSender{}
	rt.SetSender(sender)
	engine := &ReasoningEngine{runtime: rt}

	// 先正常回一条，确认通道是通的。
	engine.sendReply("在的", replyIntent{QuoteTarget: "msg-1"})
	require.Equal(t, 1, sender.count(), "关停前应正常发送")

	// 关停运行时。
	require.NoError(t, rt.Stop())

	// 关停后在途的回复任务 → 不应再发出去（僵尸回复）。
	for i := 0; i < 3; i++ {
		engine.sendReply("在的", replyIntent{QuoteTarget: "msg-2"})
	}
	assert.Equal(t, 1, sender.count(), "运行时关停后不应再发送回复")
}

// TestReplyDispatcherUsesPersistentStoreWhenDBReady 验证生产接线真正接上持久化去重。
func TestReplyDispatcherUsesPersistentStoreWhenDBReady(t *testing.T) {
	openWiringTestDB(t)

	first := NewRuntime(RuntimeOptions{SessionID: "wire-persistent", Platform: "test"})
	firstSender := &wiringSender{}
	first.SetSender(firstSender)
	require.NotNil(t, first.dispatcher, "SetSender 后必须有投递器")
	require.True(t, first.dispatcher.HasDedupStore(), "数据库可用时必须使用持久化去重 store")

	engine := &ReasoningEngine{runtime: first}
	engine.sendReply("在的", replyIntent{QuoteTarget: "msg-1"})
	require.Equal(t, 1, firstSender.count(), "第一次应正常发送")

	// 用同库再装配一个 Runtime，模拟进程重启后的新 dispatcher；
	// 它没有 first 的内存 map，只能靠持久化键挡住重放。
	second := NewRuntime(RuntimeOptions{SessionID: "wire-persistent", Platform: "test"})
	secondSender := &wiringSender{}
	second.SetSender(secondSender)
	require.True(t, second.dispatcher.HasDedupStore(), "重启后的 Runtime 也应接入持久化 store")

	secondEngine := &ReasoningEngine{runtime: second}
	secondEngine.sendReply("在的", replyIntent{QuoteTarget: "msg-1"})
	assert.Equal(t, 0, secondSender.count(), "跨 Runtime/重启的同一键不得重复发送")
}

// TestReplyDispatcherWarnsAndFallsBackWhenDBUnavailable 验证数据库不可用不伪装成持久化。
func TestReplyDispatcherWarnsAndFallsBackWhenDBUnavailable(t *testing.T) {
	// db.Get 是惰性打开；显式释放默认库，避免单例句柄泄漏到后续 RunCycle 测试。
	if gdb, err := db.Get(); err == nil && gdb != nil {
		_ = db.Close()
	}
	rt := NewRuntime(RuntimeOptions{SessionID: "wire-no-db", Platform: "test"})
	rt.dispatcher = newReplyDispatcherWithDedupDB(
		&wiringSender{},
		nil,
		errors.New("forced database unavailable"),
	)
	require.NotNil(t, rt.dispatcher)
	assert.False(t, rt.dispatcher.HasDedupStore(), "无库时必须显式降级，不能假装有持久化 store")
}
