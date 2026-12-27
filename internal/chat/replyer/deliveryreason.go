package replyer

// 投递失败的**分类层**（回复去重键要不要保留，取决于这次失败到底送没送到）。
//
// 这个文件只做一件事：把一个投递错误翻译成 `contracts.DeliveryOutcome`。
// 它**不决定**要不要重发 —— 那是上层的事；它只回答两个事实：
//
//  1. 消息**送到了没有**（Kind）：
//     - failed_definite  = 确定没送到（限流 / 5xx / 网络抖动 / 鉴权失效 …）
//     - failed_ambiguous = **可能已经送到**（超时、回执丢失、连接中断 …）
//  2. 这个错误**本身**是不是瞬时的（Retryable）。
//
// 两个字段是**正交**的：超时是瞬时错误（Retryable=true），但投递结果不确定
// （Kind=failed_ambiguous）⇒ 依然**不能**重发（重发会让用户收到两条一样的消息）。
//
// 分层：
//
//   - **共享分类器** contracts.ClassifyDeliveryError 负责平台侧原始错误
//     （按文本/错误类型启发式判定，并给出一张 Hermes 口径的映射表）；
//   - 本文件额外处理**模型侧**错误 `*llm.Error` —— 它带显式的 `ErrorKind`
//     （限流 / 超时 / 服务端 / 网络 / 鉴权 / 请求非法），比文本猜测可靠得多。
//
// Hermes 口径（reference/hermes-agent-main/tools/bot_mode_dm.py:463-466、:588-589、
// :609-613）：**确定未投递才允许重发；不确定就明确 "Do not resend"**。

import (
	"errors"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/llm"
)

// ClassifyDeliveryFailure 把一次投递失败分类成结构化的投递结果。
//
// 判定顺序：
//
//  1. err == nil ⇒ 视为成功（sent）。
//  2. 错误已经带着分类结果（contracts.DeliveryError，平台层/投递层包装过）
//     ⇒ **直接采用**它的判断（那一层更懂那次投递的具体情况）。
//  3. 错误是 `*llm.Error` ⇒ 按 `ErrorKind` 映射（显式分类，优先级最高）。
//  4. 其余错误 ⇒ 交给共享分类器 contracts.ClassifyDeliveryError。
//
// 返回值**永远**带一个非空 Kind（未知错误 fail closed ⇒ failed_ambiguous）。
func ClassifyDeliveryFailure(err error) contracts.DeliveryOutcome {
	if err == nil {
		return contracts.DeliveryOutcome{Kind: contracts.DeliverySent}
	}

	// ① 已经被上层分类过 ⇒ 直接采用它的判断（不覆盖）。
	if outcome, ok := contracts.DeliveryOutcomeOf(err); ok && outcome.Kind != "" {
		return outcome
	}

	// ② 模型侧错误带显式 ErrorKind ⇒ 按 Kind 映射（比文本猜测可靠）。
	var llmErr *llm.Error
	if errors.As(err, &llmErr) {
		return outcomeForLLMErrorKind(llmErr)
	}

	// ③ 平台侧原始错误 ⇒ 共享分类器（Hermes 口径的映射表）。
	return contracts.ClassifyDeliveryError(err)
}

// outcomeForLLMErrorKind 把模型侧的 ErrorKind 映射成投递结果。
//
// 映射表（Hermes 口径，**超时归 ambiguous** 是这张表最关键的一行）：
//
//	| ErrorKind              | Kind              | Retryable | 依据                       |
//	|------------------------|-------------------|-----------|----------------------------|
//	| ErrRateLimit (限流)    | failed_definite   | true      | 确定未送达 ⇒ 可以重发       |
//	| ErrServer (5xx)        | failed_definite   | true      | 确定未送达 ⇒ 可以重发       |
//	| ErrNetwork (网络抖动)  | failed_definite   | true      | 确定未送达 ⇒ 可以重发       |
//	| **ErrTimeout (超时)**  | **failed_ambiguous** | true   | **可能已送达 ⇒ 禁止重发**   |
//	| ErrAuth (鉴权失效)     | failed_definite   | false     | 确定未送达，重试也没用       |
//	| ErrBadRequest (请求非法) | failed_definite | false     | 确定未送达，重试也没用       |
//	| ErrCanceled (被取消)   | failed_ambiguous  | false     | 可能已送达 ⇒ 禁止重发       |
//	| ErrUnknown (未知)      | 交给共享分类器兜底 | —         | fail closed                 |
//
// Retryable 取自 `(*llm.Error).Retryable()` —— 那是**底层错误性质**的权威判定，
// 不在这里另造一张表。
func outcomeForLLMErrorKind(e *llm.Error) contracts.DeliveryOutcome {
	if e == nil {
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedAmbiguous,
			Reason:    contracts.DeliveryReasonUnknown,
			Retryable: false,
		}
	}
	switch e.Kind {
	case llm.ErrTimeout:
		// 超时：请求可能已经到达平台，只是回执没回来 ⇒ 可能已送达，禁止重发。
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedAmbiguous,
			Reason:    contracts.DeliveryReasonTimeout,
			Retryable: e.Retryable(),
		}
	case llm.ErrCanceled:
		// 被取消：同样可能已经发出去 ⇒ fail closed，禁止重发。
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedAmbiguous,
			Reason:    contracts.DeliveryReasonCancelled,
			Retryable: e.Retryable(),
		}
	case llm.ErrRateLimit:
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonRateLimited,
			Retryable: e.Retryable(),
		}
	case llm.ErrServer:
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonServerError,
			Retryable: e.Retryable(),
		}
	case llm.ErrNetwork:
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonNetwork,
			Retryable: e.Retryable(),
		}
	case llm.ErrAuth:
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonAuth,
			Retryable: e.Retryable(),
		}
	case llm.ErrBadRequest:
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonInvalid,
			Retryable: e.Retryable(),
		}
	default:
		// 未知 Kind：交给共享分类器兜底（它会按文本再判一次，
		// 判不出来就 fail closed 成 failed_ambiguous）。
		return contracts.ClassifyDeliveryError(e)
	}
}
