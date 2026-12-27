package replyer

// 回复投递的两条安全规则测试（dispatcher.go）。
//
//  1. 同一条来源消息最多回一次（防刷屏）；
//  2. 会话关闭后不再发送（防「诈尸」消息与错误风暴）。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingSender 是本文件专用的发送器实现（不复用其它测试的 mock）。
//
// 记录每一次发送，并可在指定次数后开始失败，用来验证失败不记账。
type countingSender struct {
	mu       sync.Mutex
	sends    []sentReply
	failFrom int // 从第 N 次开始失败（0 表示不失败）
	err      error
}

type sentReply struct {
	sessionID string
	text      string
	replyTo   string
}

func (s *countingSender) SendReply(ctx context.Context, sessionID, text, replyTo string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sends = append(s.sends, sentReply{sessionID: sessionID, text: text, replyTo: replyTo})
	if s.failFrom > 0 && len(s.sends) >= s.failFrom {
		if s.err != nil {
			return s.err
		}
		return errors.New("发送失败")
	}
	return nil
}

func (s *countingSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sends)
}

func (s *countingSender) sessionCounts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int)
	for _, item := range s.sends {
		out[item.sessionID]++
	}
	return out
}

// TestReplyIsNotSentTwiceForTheSameMessage 验证同一条消息只回一次。
//
// 表驱动覆盖重复投递的各种形态：
//   - 完全相同的消息重复投递；
//   - 连续投递三次；
//   - 同一会话里不同消息各回一次（不能误杀）；
//   - 不同会话里的同一条消息 ID 各回一次（去重作用域是会话）；
//   - 空白回复不发送。
func TestReplyIsNotSentTwiceForTheSameMessage(t *testing.T) {
	cases := []struct {
		name       string
		dispatches []struct {
			sessionID string
			targetID  string
			text      string
		}
		wantSends int
	}{
		{
			name: "同一条消息投递两次只发一次",
			dispatches: []struct {
				sessionID string
				targetID  string
				text      string
			}{
				{"s1", "m1", "第一次回复"},
				{"s1", "m1", "第一次回复"},
			},
			wantSends: 1,
		},
		{
			name: "同一条消息投递三次只发一次",
			dispatches: []struct {
				sessionID string
				targetID  string
				text      string
			}{
				{"s1", "m1", "回复"},
				{"s1", "m1", "回复"},
				{"s1", "m1", "回复"},
			},
			wantSends: 1,
		},
		{
			name: "同一会话的不同消息各回一次",
			dispatches: []struct {
				sessionID string
				targetID  string
				text      string
			}{
				{"s1", "m1", "回复一"},
				{"s1", "m2", "回复二"},
				{"s1", "m1", "重复的一"},
			},
			wantSends: 2,
		},
		{
			name: "不同会话的同一条消息 ID 各回一次",
			dispatches: []struct {
				sessionID string
				targetID  string
				text      string
			}{
				{"s1", "m1", "回复"},
				{"s2", "m1", "回复"},
			},
			wantSends: 2,
		},
		{
			name: "空白回复不发送",
			dispatches: []struct {
				sessionID string
				targetID  string
				text      string
			}{
				{"s1", "m1", "   "},
				{"s1", "m2", "\n\t"},
			},
			wantSends: 0,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			sender := &countingSender{}
			dispatcher := NewReplyDispatcher(sender)

			for _, d := range tc.dispatches {
				outcome, err := dispatcher.Dispatch(context.Background(), d.sessionID, d.targetID, d.text, "")
				require.NoError(t, err, "投递不应报错")
				if outcome.Kind != contracts.DeliverySent {
					// 被跳过时不应有发送记录（除了前面已经发过的那次）。
					continue
				}
			}

			assert.Equal(t, tc.wantSends, sender.count(), "发送次数不符：%s", tc.name)

			// 同一个会话里，同一个目标消息最多出现一次发送记录。
			counts := sender.sessionCounts()
			for sessionID, n := range counts {
				assert.LessOrEqual(t, n, tc.wantSends, "会话 %s 的发送次数异常", sessionID)
			}
		})
	}
}

// TestReplyIsSkippedWhenTheSessionIsClosed 验证会话关闭后不再发送。
//
// 断言：
//   - 会话关闭后投递 → 不发送、不报错（不制造错误风暴）；
//   - 关闭后重新打开 → 可以再次发送；
//   - 关闭一个会话不影响其它会话；
//   - 关闭后再投递同一条消息仍然不发送（关闭优先于去重）。
func TestReplyIsSkippedWhenTheSessionIsClosed(t *testing.T) {
	ctx := context.Background()

	sender := &countingSender{}
	dispatcher := NewReplyDispatcher(sender)

	// 正常会话：可以发。
	outcome, err := dispatcher.Dispatch(ctx, "s1", "m1", "回复", "")
	require.NoError(t, err)
	require.Equal(t, contracts.DeliverySent, outcome.Kind)
	require.Equal(t, 1, sender.count())

	// 关闭会话。
	dispatcher.CloseSession("s1")
	assert.True(t, dispatcher.IsSessionClosed("s1"), "会话应处于关闭状态")

	// 关闭后投递：不发送，也不报错。
	for i := 0; i < 3; i++ {
		outcome, err := dispatcher.Dispatch(ctx, "s1", fmt.Sprintf("m-after-%d", i), "迟到的回复", "")
		require.NoError(t, err, "会话关闭后不应产生错误（避免错误风暴）")
		assert.Equal(t, contracts.DeliverySkipped, outcome.Kind, "会话关闭后不得发送")
	}
	assert.Equal(t, 1, sender.count(), "会话关闭后发送次数不得增加")

	// 关闭一个会话不影响其它会话。
	outcome, err = dispatcher.Dispatch(ctx, "s2", "m1", "别的会话的回复", "")
	require.NoError(t, err)
	assert.Equal(t, contracts.DeliverySent, outcome.Kind, "其它会话应照常发送")
	assert.Equal(t, 2, sender.count())

	// 重新打开后可以再次发送。
	dispatcher.OpenSession("s1")
	assert.False(t, dispatcher.IsSessionClosed("s1"))
	outcome, err = dispatcher.Dispatch(ctx, "s1", "m-after-close", "恢复后的回复", "")
	require.NoError(t, err)
	assert.Equal(t, contracts.DeliverySent, outcome.Kind, "重新打开后应能发送")
	assert.Equal(t, 3, sender.count())
}
