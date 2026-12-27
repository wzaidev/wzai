package sendservice

// 本文件验证"投递结果结构化"：
//   - 出口能区分**确定没发**（failed_definite）与**可能已发**（failed_ambiguous），
//     上层据此决定能不能重发（重复消息 vs 永久丢消息）；
//   - **分段投递**时 outcome 记录"已发第几段 / 共几段"，
//     并且前段已发 ⇒ 整条不可重发（重发会重复已送达的那几段）。

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
)

// outcomeSender 是按次序返回错误的假发送器。
//
// failAt 是"第几次调用开始失败"（1 起算；0 表示从不失败）。
type outcomeSender struct {
	mu     sync.Mutex
	calls  int
	failAt int
	err    error
	id     string
}

func (s *outcomeSender) Send(_ context.Context, _ string, _ []datamodel.Component, _ contracts.OutboundOptions) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.failAt > 0 && s.calls >= s.failAt {
		return "", s.err
	}
	return s.id, nil
}

func (s *outcomeSender) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// TestSendOutcomeDistinguishesDefiniteAndAmbiguousFailures 验证出口能把
// "确定没送到"与"可能已送到"分开 —— 前者可能可以重发，后者**绝不**能重发。
func TestSendOutcomeDistinguishesDefiniteAndAmbiguousFailures(t *testing.T) {
	cases := []struct {
		name          string
		sendErr       error
		wantKind      contracts.DeliveryKind
		wantRetry     bool
		wantCanResend bool
		wantFailed    bool
	}{
		{
			name:          "目标不存在 ⇒ 确定没送到，且重试也没用",
			sendErr:       errors.New("target chat not found"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetry:     false,
			wantCanResend: false,
			wantFailed:    true,
		},
		{
			name:          "鉴权失效 ⇒ 确定没送到，且重试也没用",
			sendErr:       errors.New("unauthorized: invalid bot token"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetry:     false,
			wantCanResend: false,
			wantFailed:    true,
		},
		{
			name:          "超时 ⇒ 可能已送到，绝不可重发",
			sendErr:       errors.New("i/o timeout while sending message"),
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetry:     true,
			wantCanResend: false,
			wantFailed:    true,
		},
		{
			name:          "连接中断 ⇒ 可能已送到，绝不可重发",
			sendErr:       errors.New("connection reset by peer"),
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetry:     true,
			wantCanResend: false,
			wantFailed:    true,
		},
		{
			name:          "成功 ⇒ sent",
			sendErr:       nil,
			wantKind:      contracts.DeliverySent,
			wantRetry:     false,
			wantCanResend: false,
			wantFailed:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := &outcomeSender{id: "pm-1"}
			if tc.sendErr != nil {
				sender.err = tc.sendErr
				sender.failAt = 1
			}
			svc := NewService(sender, nil, 100)

			res, err := svc.SendText(context.Background(), "hello", SendOptions{StreamID: "s1"})

			// 出口形状：失败时**也**返回结果，outcome 拿得到。
			require.NotNil(t, res, "失败时也必须返回结果，outcome 才拿得到")
			outcome := res.Outcome
			assert.Equal(t, tc.wantKind, outcome.Kind, "投递结果类别必须正确")
			assert.Equal(t, tc.wantRetry, outcome.Retryable, "Retryable 必须正确")
			assert.Equal(t, tc.wantCanResend, outcome.CanResend(), "能否重发的判定必须正确")
			assert.Equal(t, tc.wantFailed, outcome.Failed(), "是否失败的判定必须正确")

			if tc.sendErr == nil {
				require.NoError(t, err)
				assert.True(t, res.Sent)
				return
			}

			// 失败：错误必须同时携带同一份 outcome（跨包边界不丢）。
			require.Error(t, err)
			fromErr, ok := contracts.DeliveryOutcomeOf(err)
			require.True(t, ok, "投递错误必须携带结构化结果")
			assert.Equal(t, outcome.Kind, fromErr.Kind, "错误里的结果必须与结果一致")
			assert.Equal(t, outcome.Segments, fromErr.Segments)
			assert.Equal(t, outcome.Total, fromErr.Total)
			assert.False(t, fromErr.CanResend(), "失败_ambiguous 绝不可重发")
		})
	}
}

// TestPartialSegmentDeliveryReportsHowManySegmentsWereSent 验证分段投递
// 中途失败时，outcome 说清"已经发出去了几段、共几段"，并且**整条不可重发**
// —— 重发会把已送达的那几段再发一遍（重复消息事故）。
func TestPartialSegmentDeliveryReportsHowManySegmentsWereSent(t *testing.T) {
	// 三句话，每句恰好 100 字 ⇒ 被拆成 3 段（每段一个句子）。
	sentence := strings.Repeat("甲", 99) + "。"
	text := sentence + sentence + sentence

	sender := &outcomeSender{
		id:     "pm-1",
		failAt: 2, // 第 2 段失败
		err:    errors.New("target chat not found"),
	}
	svc := NewService(sender, nil, 100)

	res, err := svc.SendText(context.Background(), text, SendOptions{StreamID: "s1"})
	require.Error(t, err, "第 2 段失败必须上抛错误")
	require.NotNil(t, res)

	// ① 已经发出去了几段 / 共几段。
	assert.Equal(t, 1, res.Outcome.Segments, "必须报出已成功发出的段数")
	assert.Equal(t, 3, res.Outcome.Total, "必须报出总分段数")

	// ② 前段已发 ⇒ 整条**不该**重发（重发会重复已送达的那一段）。
	assert.False(t, res.Outcome.Retryable, "前段已发 ⇒ Retryable 必须为 false")
	assert.False(t, res.Outcome.CanResend(), "前段已发 ⇒ 绝不可重发")

	// ③ 整条处于"半送达"状态 ⇒ 归入 ambiguous（部分送达 = 送达情况未知）。
	assert.Equal(t, contracts.DeliveryFailedAmbiguous, res.Outcome.Kind,
		"部分投递 ⇒ 整条是 ambiguous（不是 failed_definite）")

	// ④ 第 3 段**没有**被尝试（失败即停，不会继续往后发）。
	assert.Equal(t, 2, sender.callCount(), "失败后不得继续投递后面的段")

	// ⑤ 错误里携带同一份 outcome（跨包边界不丢）。
	fromErr, ok := contracts.DeliveryOutcomeOf(err)
	require.True(t, ok, "投递错误必须携带结构化结果")
	assert.Equal(t, 1, fromErr.Segments)
	assert.Equal(t, 3, fromErr.Total)
	assert.False(t, fromErr.CanResend(), "部分投递 ⇒ 错误里也必须标明不可重发")
}
