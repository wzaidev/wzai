package sendservice

// 本文件是投递层的**出口形状**：把一次投递（含分段投递）变成结构化的
// contracts.DeliveryOutcome，并把它挂到错误上。
//
// 分工：
//   - **分类**（这个错误是"确定没发"还是"可能已发"）由共享分类器
//     contracts.ClassifyDeliveryError 负责 —— replyer / platformio / send
//     三方共用**同一张映射表**，不漂移；
//   - **出口形状**（分段进度、部分投递 ⇒ 不可重发）只由本文件负责 ——
//     因为只有投递层知道"前几段到底发出去没有"。
//
// 口径对齐 Hermes：
//   - reference/hermes-agent-main/gateway/stream_consumer_fallback.py:284-290
//     （`_send_failure_may_have_delivered`：只有超时类失败才算"可能已送达"）；
//   - reference/hermes-agent-main/tools/bot_mode_dm.py:609-613
//     （"Live admission outcome unknown: … Do not resend."）。

import (
	"github.com/maibot/maibot/internal/contracts"
)

// newDeliveryError 把投递结果挂到错误上，返回可跨包边界传递的错误。
//
// cause 的文本会先脱敏（凭据不能进日志/模型上下文），
// 但**原始错误链保留**（errors.Is / errors.As 仍然可用）。
func newDeliveryError(outcome contracts.DeliveryOutcome, cause error) error {
	if outcome.Reason == "" && cause != nil {
		outcome.Reason = RedactSensitive(cause.Error())
	}
	var inner error
	if cause != nil {
		inner = newRedactedError(RedactSensitive(cause.Error()), cause)
	}
	return &contracts.DeliveryError{Outcome: outcome, Err: inner}
}

// classifyDeliveryFailure 把投递错误分类成结构化的投递结果。
//
// 与共享分类器的差别只有一处：**Reason 用脱敏后的原始错误文本覆盖分类标签**
// —— 分类标签没有上下文（"投递超时"），排查时需要看到"哪个接口、什么错"，
// 而原始文本里的凭据必须先打码。
func classifyDeliveryFailure(err error) contracts.DeliveryOutcome {
	outcome := contracts.ClassifyDeliveryError(err)
	if err != nil {
		outcome.Reason = RedactSensitive(err.Error())
	}
	return outcome
}

// deliveryFailureOutcome 把一次投递失败整理成最终结果。
//
// 语义（Lead 点名的 bug ⑩：前段已发、后段失败 ⇒ 重发会重复已发段）：
//
//   - 前段**确实送达**了（segments > 0）⇒ 整条消息处于"半送达"状态 ⇒
//     Kind=failed_ambiguous（整条重发会重复送达前段）；
//   - 同时 Retryable 压成 false —— 即使底层错误本身是瞬时的，
//     **整条**也不能靠重试解决（只能重发剩下的段）。
//
// segments 是已经成功发出的段数，total 是总分段数。
func deliveryFailureOutcome(outcome contracts.DeliveryOutcome, segments, total int) contracts.DeliveryOutcome {
	outcome.Segments = segments
	outcome.Total = total
	if segments > 0 {
		outcome.Kind = contracts.DeliveryFailedAmbiguous
		outcome.Retryable = false
	}
	return outcome
}

// sentDeliveryOutcome 构造一次成功投递的结果。
func sentDeliveryOutcome(segments, total int) contracts.DeliveryOutcome {
	return contracts.DeliveryOutcome{
		Kind:     contracts.DeliverySent,
		Segments: segments,
		Total:    total,
	}
}

// skippedDeliveryOutcome 构造一个"没有尝试投递"的结果。
//
// 用于内容为空这类**根本没发出去**的情况：既不是成功，也不是失败，
// 更没有"重试"这个概念（nothing was sent, nothing to retry）。
func skippedDeliveryOutcome(reason string) contracts.DeliveryOutcome {
	return contracts.DeliveryOutcome{
		Kind:   contracts.DeliverySkipped,
		Reason: reason,
	}
}
