package replyer

// 投递失败分类 + 去重键保留规则的测试。
//
// 钉住两条硬规则：
//
//  1. **分类规则**：限流 / 5xx / 网络抖动 ⇒ 确定没送到（可重发）；
//     鉴权 / 请求非法 / 目标不存在 ⇒ 确定没送到但重试无用；
//     **超时 ⇒ 可能已送到 ⇒ 禁止重发**（Hermes 口径）。
//  2. **去重键规则**：failed_ambiguous **必须保留**去重键（否则用户收到两条），
//     failed_definite **必须撤销**去重键（否则限流抖动一次回复就永久丢失）。

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/llm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sequencedSender 按预设顺序返回错误，之后一律成功。
//
// 与 reply_safety_test.go 里的 countingSender 不同：它能精确控制
// "第一次失败、第二次成功"这种序列。
type sequencedSender struct {
	mu    sync.Mutex
	errs  []error
	calls int
}

// SendReply 按序列返回错误。
func (s *sequencedSender) SendReply(context.Context, string, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if len(s.errs) >= s.calls {
		return s.errs[s.calls-1]
	}
	return nil
}

// callCount 返回被调用了几次。
func (s *sequencedSender) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// TestDeliveryOutcomeClassifiesTransientAndPermanentFailures 验证投递失败的分类规则。
//
// 表驱动覆盖两类错误来源：
//   - **模型侧** `*llm.Error`（带显式 ErrorKind，优先按 Kind 映射）；
//   - **平台侧**原始错误（按共享分类器 contracts.ClassifyDeliveryError 判定）。
//
// 每行断言三件事：Kind（投递确定性）、Retryable（错误性质）、CanResend（综合判定）。
//
// ⚠️ 最关键的一行是**超时**：它的底层错误是瞬时的（Retryable=true），
// 但投递结果**不确定**（failed_ambiguous）⇒ 依然**不能**重发。
func TestDeliveryOutcomeClassifiesTransientAndPermanentFailures(t *testing.T) {
	cases := []struct {
		name          string
		err           error
		wantKind      contracts.DeliveryKind
		wantRetryable bool
		wantCanResend bool
	}{
		{
			name:          "限流（模型侧 ErrorKind）⇒ 确定未送达，可重发",
			err:           &llm.Error{Kind: llm.ErrRateLimit, Message: "触发限流"},
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantCanResend: true,
		},
		{
			name:          "限流（平台侧 429 文本）⇒ 确定未送达，可重发",
			err:           errors.New("429 too many requests"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantCanResend: true,
		},
		{
			name:          "服务端错误（5xx）⇒ 确定未送达，可重发",
			err:           errors.New("503 service unavailable"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantCanResend: true,
		},
		{
			name:          "网络抖动（连接被拒）⇒ 确定未送达，可重发",
			err:           errors.New("connection refused"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantCanResend: true,
		},
		{
			name:          "超时（模型侧 ErrorKind）⇒ 可能已送达，禁止重发",
			err:           &llm.Error{Kind: llm.ErrTimeout, Message: "等待回执超时"},
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: true,
			wantCanResend: false,
		},
		{
			name:          "超时（平台侧 deadline）⇒ 可能已送达，禁止重发",
			err:           context.DeadlineExceeded,
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: true,
			wantCanResend: false,
		},
		{
			name:          "鉴权失败 ⇒ 确定未送达，重试无用",
			err:           &llm.Error{Kind: llm.ErrAuth, Message: "令牌失效"},
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: false,
			wantCanResend: false,
		},
		{
			name:          "请求非法（400）⇒ 确定未送达，重试无用",
			err:           errors.New("400 bad request"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: false,
			wantCanResend: false,
		},
		{
			name:          "目标不存在（404）⇒ 确定未送达，重试无用",
			err:           errors.New("404 chat not found"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: false,
			wantCanResend: false,
		},
		{
			name:          "连接中断 ⇒ 可能已送达，禁止重发",
			err:           errors.New("connection reset by peer"),
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: true,
			wantCanResend: false,
		},
		{
			name:          "请求被取消 ⇒ 可能已送达，禁止重发",
			err:           context.Canceled,
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: false,
			wantCanResend: false,
		},
		{
			name:          "未知错误 ⇒ fail closed，按最坏情况禁止重发",
			err:           errors.New("boom"),
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: false,
			wantCanResend: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			outcome := ClassifyDeliveryFailure(tc.err)
			assert.Equal(t, tc.wantKind, outcome.Kind, "投递确定性分类不符")
			assert.Equal(t, tc.wantRetryable, outcome.Retryable, "错误性质分类不符")
			assert.Equal(t, tc.wantCanResend, outcome.CanResend(), "重发判定不符")
			assert.NotEmpty(t, outcome.Reason, "必须给出人类可读的原因")
			// 原因里绝不能出现凭据（原因只放分类标签/脱敏文本）。
			assert.NotContains(t, outcome.Reason, "token=", "原因文本不得带凭据")
		})
	}

	// nil 错误 ⇒ 视为成功。
	assert.Equal(t, contracts.DeliverySent, ClassifyDeliveryFailure(nil).Kind,
		"nil 错误应当视为投递成功")

	// 已经被上层分类过的错误 ⇒ 直接采用它的判断（不覆盖）。
	pre := &contracts.DeliveryError{
		Outcome: contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedAmbiguous,
			Reason:    "投递层已判定：可能已送达",
			Retryable: false,
		},
	}
	got := ClassifyDeliveryFailure(pre)
	assert.Equal(t, contracts.DeliveryFailedAmbiguous, got.Kind, "已分类的错误不得被覆盖")
	assert.Equal(t, "投递层已判定：可能已送达", got.Reason, "已分类的原因不得被覆盖")
}

// TestDispatcherOnlyAllowsResendForDefiniteFailures 验证去重键的记不记取决于失败类别。
//
// 表驱动覆盖三种失败：
//   - **failed_ambiguous**（超时）⇒ 去重键**保留** ⇒ 同一个 key 再次投递被**拒绝**
//     ⇒ 用户不会收到两条一样的消息；
//   - **failed_definite**（限流）⇒ 去重键**撤销** ⇒ 同一个 key 再次投递**允许**
//     ⇒ 限流抖动一次不会把回复永久丢掉；
//   - **failed_definite**（鉴权失效）⇒ 同样撤销去重键（允许再次投递尝试），
//     但 CanResend() 单独表达"值不值得重试"（鉴权失效重试也没用）。
func TestDispatcherOnlyAllowsResendForDefiniteFailures(t *testing.T) {
	cases := []struct {
		name string
		// firstErr 是第一次投递时发送器返回的错误。
		firstErr error
		// wantFirstKind 是第一次投递失败后的投递判定。
		wantFirstKind contracts.DeliveryKind
		// wantResendAllowed 表示同一个 key 再次投递是否**被允许**（去重键是否撤销）。
		wantResendAllowed bool
	}{
		{
			name:              "超时（可能已送达）⇒ 保留去重键，禁止重发",
			firstErr:          context.DeadlineExceeded,
			wantFirstKind:     contracts.DeliveryFailedAmbiguous,
			wantResendAllowed: false,
		},
		{
			name:              "连接中断（可能已送达）⇒ 保留去重键，禁止重发",
			firstErr:          errors.New("connection reset by peer"),
			wantFirstKind:     contracts.DeliveryFailedAmbiguous,
			wantResendAllowed: false,
		},
		{
			name:              "限流（确定未送达）⇒ 撤销去重键，允许重发",
			firstErr:          errors.New("429 too many requests"),
			wantFirstKind:     contracts.DeliveryFailedDefinite,
			wantResendAllowed: true,
		},
		{
			name:              "鉴权失效（确定未送达）⇒ 撤销去重键，允许再次尝试",
			firstErr:          errors.New("401 unauthorized"),
			wantFirstKind:     contracts.DeliveryFailedDefinite,
			wantResendAllowed: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			sender := &sequencedSender{errs: []error{tc.firstErr}}
			dispatcher := NewReplyDispatcher(sender)

			// 第一次投递：失败。
			outcome, err := dispatcher.Dispatch(ctx, "s1", "m1", "回复", "")
			require.Error(t, err, "第一次投递应当报错")
			assert.Equal(t, tc.wantFirstKind, outcome.Kind, "投递判定不符")

			// 第二次投递：同一个 key。
			second, err := dispatcher.Dispatch(ctx, "s1", "m1", "回复", "")
			require.NoError(t, err, "被拒绝的重发不应报错")

			if tc.wantResendAllowed {
				// 允许重发 ⇒ 发送器被再次调用（第二次成功）。
				assert.Equal(t, contracts.DeliverySent, second.Kind, "允许重发时应真的发出去")
				assert.Equal(t, 2, sender.callCount(), "允许重发时应产生第二次发送")
			} else {
				// 禁止重发 ⇒ 被去重键拦下，发送器**没有**被再次调用。
				assert.Equal(t, contracts.DeliverySkipped, second.Kind, "禁止重发时应被去重键拦下")
				assert.Equal(t, 1, sender.callCount(), "禁止重发时不得产生第二次发送")
			}
		})
	}
}
