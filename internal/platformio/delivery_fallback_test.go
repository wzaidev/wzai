package platformio

// 投递错误分类入口 + **兜底可计数**的测试。
//
// 钉住两条规则：
//
//  1. **公开分类入口** ClassifyDeliveryError 对**裸 error** 也能给出结构化判定
//     （宿主 Sender 返回的就是裸 error —— 那是最大的兜底来源）；
//  2. **走了文本启发式的次数可计数**（platformio.DeliveryHeuristicCount）
//     ⇒ 那条最大的兜底来源**不再不可见** ✓。
//
// 关键区别（两个计数不是一回事）：
//   - **启发式计数**：靠错误文本/状态码**猜**出来的（猜出来了，但来源不可靠）；
//   - **兜底计数**：连猜都猜不出来（unknown）⇒ 按最坏情况处理。

import (
	"errors"
	"testing"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHostBareErrorIsCountedAsHeuristicFallback 验证宿主裸 error 会被计入启发式计数。
//
// 表驱动覆盖三类裸 error：
//   - 带 HTTP 状态码（429 / 401）⇒ 启发式判定（计入启发式计数）；
//   - 纯中文（"平台拒绝：内容违规"）⇒ 文本启发式（计入启发式计数）；
//   - 完全无法判定（"boom"）⇒ 文本启发式 + 落入兜底（两个计数都涨）。
//
// ⚠️ 已经带结构化判定的错误（contracts.DeliveryError）⇒ **不**计入启发式
// （它不是"猜"出来的）✓。
func TestHostBareErrorIsCountedAsHeuristicFallback(t *testing.T) {
	cases := []struct {
		name string
		// err 是要分类的错误。
		err error
		// wantKind 是期望的投递判定。
		wantKind contracts.DeliveryKind
		// wantRetryable 是期望的错误性质。
		wantRetryable bool
		// wantHeuristic 表示是否应当计入**启发式**计数。
		wantHeuristic bool
		// wantFallback 表示是否应当计入**兜底**计数（判不出来）。
		wantFallback bool
	}{
		{
			name:          "裸 error 带 429 ⇒ 按状态码判定（启发式）",
			err:           errors.New("429 too many requests"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantHeuristic: true,
		},
		{
			name:          "裸 error 带 401 ⇒ 按状态码判定（启发式）",
			err:           errors.New("401 unauthorized"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: false,
			wantHeuristic: true,
		},
		{
			name:          "裸 error 英文文本 ⇒ 文本启发式（限流）",
			err:           errors.New("rate limit exceeded"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantHeuristic: true,
		},
		{
			name:          "裸 error 纯中文 ⇒ 判不出来（fail closed + 落入兜底）",
			err:           errors.New("平台拒绝：内容违规"),
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: false,
			wantHeuristic: true,
			wantFallback:  true,
		},
		{
			name:          "裸 error 完全判不出来 ⇒ 启发式 + 落入兜底",
			err:           errors.New("boom"),
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: false,
			wantHeuristic: true,
			wantFallback:  true,
		},
		{
			name:          "已带结构化判定 ⇒ 直接采用，不算启发式",
			err:           &contracts.DeliveryError{Outcome: contracts.DeliveryOutcome{Kind: contracts.DeliveryFailedDefinite}},
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: false,
			wantHeuristic: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			heuristicBefore := DeliveryHeuristicCount()
			fallbackBefore := DeliveryFallbackCount()

			outcome := ClassifyDeliveryError(tc.err)

			assert.Equal(t, tc.wantKind, outcome.Kind, "投递判定不符")
			assert.Equal(t, tc.wantRetryable, outcome.Retryable, "错误性质不符")

			heuristicAfter := DeliveryHeuristicCount()
			fallbackAfter := DeliveryFallbackCount()

			if tc.wantHeuristic {
				assert.Greater(t, heuristicAfter, heuristicBefore,
					"裸 error 应当计入启发式计数（否则最大的兜底来源不可见）")
			} else {
				assert.Equal(t, heuristicBefore, heuristicAfter,
					"已分类的错误不得计入启发式计数")
			}
			if tc.wantFallback {
				assert.Greater(t, fallbackAfter, fallbackBefore,
					"判不出来的错误应当计入兜底计数")
			} else {
				assert.Equal(t, fallbackBefore, fallbackAfter,
					"判得出来的错误不得计入兜底计数")
			}
		})
	}
}

// TestClassifyDeliveryErrorExposesStructuredOutcome 验证分类入口对各种错误
// 都能给出**可判定的**结构化结果（不会返回空 Kind）。
//
// 表驱动覆盖：
//   - nil 错误 ⇒ sent；
//   - 各状态码 ⇒ 对应的 Kind/Retryable；
//   - 超时 ⇒ **ambiguous**（可能已送达 ⇒ 禁止重发）✓；
//   - 已分类的错误 ⇒ 原样采用。
//
// 额外断言：任何错误的判定都**不是空 Kind** ⇒ 上层永远拿得到"能不能重发"的答案。
func TestClassifyDeliveryErrorExposesStructuredOutcome(t *testing.T) {
	cases := []struct {
		name string
		// err 是要分类的错误。
		err error
		// wantKind 是期望的投递判定。
		wantKind contracts.DeliveryKind
		// wantRetryable 是期望的错误性质。
		wantRetryable bool
		// wantCanResend 是期望的重发许可。
		wantCanResend bool
	}{
		{
			name:          "nil 错误 ⇒ 视为成功",
			err:           nil,
			wantKind:      contracts.DeliverySent,
			wantRetryable: false,
			wantCanResend: false,
		},
		{
			name:          "限流 429 ⇒ 确定未送达，可重发",
			err:           errors.New("429 too many requests"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantCanResend: true,
		},
		{
			name:          "服务端错误 500 ⇒ 确定未送达，可重发",
			err:           errors.New("500 internal server error"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantCanResend: true,
		},
		{
			name:          "目标不存在 404 ⇒ 确定未送达，不可重发",
			err:           errors.New("404 chat not found"),
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: false,
			wantCanResend: false,
		},
		{
			name:          "超时 ⇒ 可能已送达，禁止重发",
			err:           errors.New("i/o timeout"),
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: true,
			wantCanResend: false,
		},
		{
			name:          "连接中断 ⇒ 可能已送达，禁止重发",
			err:           errors.New("connection reset by peer"),
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: true,
			wantCanResend: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			outcome := ClassifyDeliveryError(tc.err)
			require.NotEmpty(t, outcome.Kind, "判定永远不能为空（上层需要重发许可的答案）")
			assert.Equal(t, tc.wantKind, outcome.Kind, "投递判定不符")
			assert.Equal(t, tc.wantRetryable, outcome.Retryable, "错误性质不符")
			assert.Equal(t, tc.wantCanResend, outcome.CanResend(), "重发许可不符")
		})
	}

	// 已分类的错误 ⇒ 原样采用（不被覆盖）。
	t.Run("已分类的错误原样采用", func(t *testing.T) {
		pre := &contracts.DeliveryError{
			Outcome: contracts.DeliveryOutcome{
				Kind:      contracts.DeliveryFailedAmbiguous,
				Reason:    "驱动层已判定：可能已送达",
				Retryable: true,
			},
		}
		got := ClassifyDeliveryError(pre)
		assert.Equal(t, contracts.DeliveryFailedAmbiguous, got.Kind, "已分类的判定不得被覆盖")
		assert.Equal(t, "驱动层已判定：可能已送达", got.Reason, "已分类的原因不得被覆盖")
	})
}
