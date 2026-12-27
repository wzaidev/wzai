package platformio

// 平台层的**投递错误分类入口**。
//
// 为什么平台层要有一层自己的分类，而不是直接用 contracts.ClassifyDeliveryError：
//
//  1. **状态码优先**。平台错误里最可靠的信号是 **HTTP 状态码**
//     （401 / 404 / 429 / 5xx），它比任何自然语言都可靠 ——
//     中文错误文本（"适配器拒绝发送"）压根匹配不上英文正则。
//     这一层先把状态码抠出来判掉，剩下的才交给共享分类器做文本启发式。
//
//  2. **兜底必须留痕**。共享分类器对"判不出来"的错误一律 fail closed
//     （failed_ambiguous ⇒ 禁止重发 ⇒ **不重复送达，但可能静默丢消息**）。
//     这个兜底是**安全**的，可它**静默** —— 没人知道有多少条消息落进了兜底。
//     所以这里对每次兜底都**记一条日志**，让"有多少条落进兜底"可以被统计。
//
//  3. **单一分类表**。判定逻辑仍然只有 contracts 那一张表；
//     本文件只做"把状态码从错误文本里抠出来"这一件预处理，
//     以及"兜底留痕"这一件可观测性的事。
//
// Hermes 口径（reference/hermes-agent-main/tools/bot_mode_dm.py:463-466、:609-613）：
// **确定未投递才允许重发；不确定就明确 "Do not resend"**。

import (
	"regexp"
	"strconv"
	"sync/atomic"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/contracts"
)

// 平台层日志器。
var deliveryLog = logger.Get("platform_io_delivery")

// deliveryFallbackCount 是"落入兜底判定"的次数。
//
// 为什么要计数：兜底判定本身是**安全**的（fail closed ⇒ 不重复送达），
// 但它**静默** —— 没人知道有多少条消息因为"判不出来"而不可重发。
// 静默的兜底是最坏的兜底 ⇒ 除了记日志，还留一个**可查询的计数**，
// 让"落进兜底的比例"能被监控。
var deliveryFallbackCount atomic.Int64

// DeliveryFallbackCount 返回落入兜底判定的累计次数。
//
// （当前进程内计数；进程重启归零。）
func DeliveryFallbackCount() int64 {
	return deliveryFallbackCount.Load()
}

// statusCodeRE 匹配错误文本里的 HTTP 状态码。
//
// 允许前置状态码文本（如 "status=429"），但要求数字**独立成词**，
// 避免把消息 ID 里的数字误当成状态码。
var statusCodeRE = regexp.MustCompile(`(?i)(?:status(?:_code)?\s*[:=]\s*|code\s*[:=]\s*)?\b([1-5][0-9]{2})\b`)

// deliveryHeuristicCount 是"走了**文本启发式**判定"的次数。
//
// 与 deliveryFallbackCount 的区别：
//   - **启发式计数**：错误没有结构化判定，靠错误文本/状态码猜出来的
//     （猜出来了 ⇒ 判定可能可靠，但**来源不可靠**）；
//   - **兜底计数**：连猜都猜不出来（unknown）⇒ 按最坏情况处理。
//
// 为什么要分开计数：宿主（aperson）侧的自定义 Sender 若只返回裸 error，
// 就**必然**走启发式 —— 那是最大的兜底来源，必须**看得见**。
var deliveryHeuristicCount atomic.Int64

// DeliveryHeuristicCount 返回"走了文本启发式判定"的累计次数。
func DeliveryHeuristicCount() int64 {
	return deliveryHeuristicCount.Load()
}

// ClassifyDeliveryError 把平台原始错误分类成结构化的投递结果（**公开入口**）。
//
// 这是 classifyPlatformDeliveryError 的对外版本 ——
// **其它包**（例如 pkg/agent 的宿主桥接驱动）遇到**裸 error** 时
// 应当调用它，这样那条路径也会被**计入启发式计数** ✓
// （否则最大的兜底来源就不可见了）。
//
// 判定顺序与 classifyPlatformDeliveryError 完全一致。
func ClassifyDeliveryError(err error) contracts.DeliveryOutcome {
	return classifyPlatformDeliveryError(err)
}

// classifyPlatformDeliveryError 把平台原始错误分类成结构化的投递结果。
//
// 判定顺序：
//
//  1. 错误已经带着分类结果（contracts.DeliveryError）⇒ **直接采用**
//     （驱动层已经判过了，不覆盖）。
//  2. 错误文本里有 **HTTP 状态码** ⇒ 按状态码判定（最可靠的信号）。
//  3. 其余 ⇒ 交给共享分类器 contracts.ClassifyDeliveryError（文本启发式）。
//  4. 共享分类器也没判出来（落到 unknown）⇒ **记一条日志**（兜底留痕）。
//
// 第 4 步是关键：静默的兜底是最坏的兜底 —— 判定本身是安全的（不重复送达），
// 但"有多少条消息因此被判定为不可重发"必须**看得见**。
func classifyPlatformDeliveryError(err error) contracts.DeliveryOutcome {
	if err == nil {
		return contracts.DeliveryOutcome{Kind: contracts.DeliverySent}
	}

	// ① 驱动层已经分类过 ⇒ 直接采用它的判断。
	if outcome, ok := contracts.DeliveryOutcomeOf(err); ok && outcome.Kind != "" {
		return outcome
	}

	// ② 状态码优先（比中文文本可靠得多）。
	if code, ok := extractStatusCode(err.Error()); ok {
		if outcome, matched := outcomeForStatusCode(code); matched {
			outcome.Reason = contracts.RedactSensitive(err.Error())
			deliveryHeuristicCount.Add(1)
			return outcome
		}
	}

	// ③ 文本启发式（共享分类器）。
	deliveryHeuristicCount.Add(1)
	outcome := contracts.ClassifyDeliveryError(err)

	// ④ 兜底留痕：判不出来 ⇒ 记一条日志，让"落进兜底"的条数可以被统计。
	//
	// ⚠️ 判定本身**不变**（仍是 failed_ambiguous ⇒ 禁止重发 ⇒ 安全），
	// 这里只是让它**可见** —— 否则就是静默兜底。
	if outcome.Kind == contracts.DeliveryFailedAmbiguous &&
		outcome.Reason == contracts.DeliveryReasonUnknown {
		deliveryFallbackCount.Add(1)
		deliveryLog.Warnf("投递失败无法判定结果（落入兜底，按最坏情况禁止重发，累计 %d 次）: %s",
			deliveryFallbackCount.Load(), contracts.RedactSensitive(err.Error()))
	}
	return outcome
}

// extractStatusCode 从错误文本里抠出 HTTP 状态码。
//
// 只认 100~599 的合法状态码；找不到返回 false。
func extractStatusCode(text string) (int, bool) {
	matches := statusCodeRE.FindStringSubmatch(text)
	if len(matches) < 2 {
		return 0, false
	}
	code, err := strconv.Atoi(matches[1])
	if err != nil || code < 100 || code > 599 {
		return 0, false
	}
	return code, true
}

// outcomeForStatusCode 按 HTTP 状态码判定投递结果。
//
// 映射表（Hermes 口径）：
//
//	| 状态码                     | Kind              | Retryable | 依据                   |
//	|----------------------------|-------------------|-----------|------------------------|
//	| 408 / 504                  | failed_ambiguous  | true      | **可能已送达** ⇒ 禁重发 |
//	| 429                        | failed_definite   | true      | 限流，确定未送达       |
//	| 5xx（其余）                | failed_definite   | true      | 服务端错误，确定未送达 |
//	| 401 / 403                  | failed_definite   | false     | 鉴权失效，重试无用     |
//	| 404                        | failed_definite   | false     | 目标不存在，重试无用   |
//	| 400 / 405 / 409 / 422      | failed_definite   | false     | 请求非法，重试无用     |
//
// 返回的第二个值表示"这个状态码是否被本表覆盖"（false ⇒ 交给共享分类器兜底）。
func outcomeForStatusCode(code int) (contracts.DeliveryOutcome, bool) {
	switch code {
	case 408, 504:
		// 请求超时 / 网关超时：平台**可能已经收下** ⇒ 可能已送达，禁止重发。
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedAmbiguous,
			Reason:    contracts.DeliveryReasonTimeout,
			Retryable: true,
		}, true
	case 429:
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonRateLimited,
			Retryable: true,
		}, true
	case 401, 403:
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonAuth,
			Retryable: false,
		}, true
	case 404:
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonNotFound,
			Retryable: false,
		}, true
	case 400, 405, 409, 422:
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonInvalid,
			Retryable: false,
		}, true
	}
	if code >= 500 && code <= 599 {
		return contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonServerError,
			Retryable: true,
		}, true
	}
	return contracts.DeliveryOutcome{}, false
}

// newPlatformDeliveryError 把结构化的投递结果挂到平台层错误上。
//
// 错误文本先脱敏（凭据不能进日志/模型上下文），原始错误链保留。
func newPlatformDeliveryError(outcome contracts.DeliveryOutcome, cause error) error {
	if outcome.Reason == "" && cause != nil {
		outcome.Reason = contracts.RedactSensitive(cause.Error())
	}
	var inner error
	if cause != nil {
		inner = &redactedDeliveryError{
			msg:   contracts.RedactSensitive(cause.Error()),
			cause: cause,
		}
	}
	return &contracts.DeliveryError{Outcome: outcome, Err: inner}
}

// redactedDeliveryError 是**对外文本已脱敏**、但保留原始错误链的错误。
type redactedDeliveryError struct {
	msg   string
	cause error
}

// Error 返回脱敏后的错误文本。
func (e *redactedDeliveryError) Error() string { return e.msg }

// Unwrap 返回原始错误，保留错误链。
func (e *redactedDeliveryError) Unwrap() error { return e.cause }
