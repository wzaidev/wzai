package contracts

// 本文件是**唯一的**投递错误分类表。
//
// 为什么分类器住在 contracts（最底层的共享词汇层）而不是某个服务层：
// internal/chat/replyer（去重键）、internal/platformio（换绑定重发）、
// internal/services/send（分段投递）三方都要用同一套判定 ——
// 放哪一层都会让另外两层依赖一个不该依赖的包（层级倒置），
// 而且**两张映射表迟早会漂移**（一处改成 fail closed、另一处没改，就出事故）。
//
// 分类口径对齐 Hermes：
//   - reference/hermes-agent-main/gateway/stream_consumer_fallback.py:284-290
//     （`_send_failure_may_have_delivered`：只有超时类失败才算"可能已送达"）；
//   - reference/hermes-agent-main/tools/bot_mode_dm.py:609-613
//     （"Live admission outcome unknown: … Do not resend."）。
//
// ⚠️ **Reason 里绝不放原始错误文本**：平台错误常常带着凭据
// （URL 里的 api_key、Bearer token、DSN 密码……）。本包只产出**分类标签**；
// 想要带上下文的完整文本，由能脱敏的那一层（internal/services/send 的
// RedactSensitive）覆盖 Reason。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
)

// 投递失败的分类标签（**不含原始错误文本** —— 凭据不能进日志/模型上下文）。
const (
	// DeliveryReasonTimeout 表示投递超时：可能已送达，禁止重发。
	DeliveryReasonTimeout = "投递超时：可能已送达，禁止重发"
	// DeliveryReasonConnectionLost 表示连接中断：可能已送达，禁止重发。
	DeliveryReasonConnectionLost = "投递连接中断：可能已送达，禁止重发"
	// DeliveryReasonCancelled 表示投递被取消：可能已送达，禁止重发。
	DeliveryReasonCancelled = "投递被取消：可能已送达，禁止重发"
	// DeliveryReasonRateLimited 表示平台限流：确定未送达，可以稍后重试。
	DeliveryReasonRateLimited = "平台限流：确定未送达，可以稍后重试"
	// DeliveryReasonServerError 表示平台服务端错误：确定未送达，可以稍后重试。
	DeliveryReasonServerError = "平台服务端错误：确定未送达，可以稍后重试"
	// DeliveryReasonNetwork 表示网络抖动：确定未送达，可以稍后重试。
	DeliveryReasonNetwork = "网络抖动：确定未送达，可以稍后重试"
	// DeliveryReasonAuth 表示平台鉴权失效：确定未送达，重试也没用。
	DeliveryReasonAuth = "平台鉴权失效：确定未送达，重试也没用"
	// DeliveryReasonNotFound 表示投递目标不存在：确定未送达，重试也没用。
	DeliveryReasonNotFound = "投递目标不存在：确定未送达，重试也没用"
	// DeliveryReasonInvalid 表示请求非法：确定未送达，重试也没用。
	DeliveryReasonInvalid = "请求非法：确定未送达，重试也没用"
	// DeliveryReasonUnknown 表示投递结果未知：按最坏情况处理，禁止重发。
	DeliveryReasonUnknown = "投递结果未知：按最坏情况处理，禁止重发"
)

var (
	// deliveryTimeoutRE 匹配超时类错误。
	deliveryTimeoutRE = regexp.MustCompile(`(?i)(i/o timeout|timed out|timeout|deadline exceeded|context deadline)`)

	// deliveryConnectionLostRE 匹配连接中断类错误。
	//
	// 连接在**请求发出之后**断掉时，平台可能已经收下并显示了这条消息 ⇒ 可能已送达。
	deliveryConnectionLostRE = regexp.MustCompile(`(?i)(connection reset|connection closed|connection aborted|broken pipe|unexpected eof|end of file|socket hang up)`)

	// deliveryAuthRE 匹配鉴权失效类错误。
	deliveryAuthRE = regexp.MustCompile(`(?i)(unauthorized|forbidden|authentication failed|auth failed|invalid token|invalid api[ _-]?key|permission denied)`)

	// deliveryNotFoundRE 匹配目标不存在类错误。
	deliveryNotFoundRE = regexp.MustCompile(`(?i)(not found|no such chat|unknown chat|chat not found)`)

	// deliveryInvalidRE 匹配请求非法类错误。
	deliveryInvalidRE = regexp.MustCompile(`(?i)(bad request|invalid argument|invalid parameter|invalid request|invalid payload)`)

	// deliveryRateLimitRE 匹配限流类错误。
	deliveryRateLimitRE = regexp.MustCompile(`(?i)(too many requests|rate limit|rate limited|flood|throttl)`)

	// deliveryServerRE 匹配服务端错误类错误。
	deliveryServerRE = regexp.MustCompile(`(?i)(internal server error|service unavailable|bad gateway|gateway timeout|server error)`)

	// deliveryNetworkRE 匹配网络抖动类错误（连接被拒 / 路由不可达 —— 这些是**确定没送达**）。
	deliveryNetworkRE = regexp.MustCompile(`(?i)(connection refused|network is unreachable|no route to host|no such host|connection attempt failed)`)

	// deliveryStatusCodeRE 匹配错误文本里的 HTTP 状态码。
	deliveryStatusCodeRE = regexp.MustCompile(`(?i)\b(400|401|403|404|405|408|409|422|429|500|502|503|504)\b`)
)

// deliveryPermanentStatusCodes 是"确定未送达、且重试也没用"的状态码。
var deliveryPermanentStatusCodes = map[string]bool{
	"400": true, "401": true, "403": true, "404": true, "405": true, "409": true, "422": true,
}

// deliveryTransientStatusCodes 是"确定未送达、但可以稍后重试"的状态码。
var deliveryTransientStatusCodes = map[string]bool{
	"408": true, "429": true, "500": true, "502": true, "503": true, "504": true,
}

// ClassifyDeliveryError 把投递错误分类成结构化的投递结果。
//
// 判定规则表：
//
//	| 底层错误                        | Kind              | Retryable | 依据                       |
//	|---------------------------------|-------------------|-----------|----------------------------|
//	| 超时 / deadline                  | failed_ambiguous  | true      | 可能已送达 ⇒ 禁止重发       |
//	| 连接中断（reset / closed / EOF） | failed_ambiguous  | true      | 可能已送达 ⇒ 禁止重发       |
//	| 请求被取消                       | failed_ambiguous  | false     | 可能已送达 ⇒ 禁止重发       |
//	| 限流 / 5xx / 网络抖动            | failed_definite   | true      | 确定未送达 ⇒ 可以重发       |
//	| 鉴权失败 / 请求非法 / 目标不存在 | failed_definite   | false     | 确定未送达，重试也没用       |
//	| 未知错误                         | failed_ambiguous  | false     | **fail closed**：不确定不重发 |
//
// Kind 与 Retryable 是**正交**的：超时底层是瞬时错误（Retryable=true），
// 但投递结果不确定（Kind=failed_ambiguous）⇒ 依然**不能**重发（见 CanResend）。
//
// 已经分类过的错误（包着 DeliveryError）直接采用它携带的判断。
func ClassifyDeliveryError(err error) DeliveryOutcome {
	if err == nil {
		return DeliveryOutcome{Kind: DeliverySent}
	}
	// 已经分类过 ⇒ 直接采用它的判断（上层比这里更懂那次投递的具体情况）。
	if outcome, ok := DeliveryOutcomeOf(err); ok && outcome.Kind != "" {
		return outcome
	}
	lower := strings.ToLower(err.Error())

	// ① 超时：可能已送达 ⇒ 禁止重发。
	if isTimeoutDeliveryError(err, lower) {
		return DeliveryOutcome{Kind: DeliveryFailedAmbiguous, Reason: DeliveryReasonTimeout, Retryable: true}
	}
	// ② 连接中断：可能已送达 ⇒ 禁止重发。
	if deliveryConnectionLostRE.MatchString(lower) {
		return DeliveryOutcome{Kind: DeliveryFailedAmbiguous, Reason: DeliveryReasonConnectionLost, Retryable: true}
	}
	// ③ 请求被取消：可能已送达 ⇒ 禁止重发。
	if errors.Is(err, context.Canceled) {
		return DeliveryOutcome{Kind: DeliveryFailedAmbiguous, Reason: DeliveryReasonCancelled, Retryable: false}
	}
	// ④ 鉴权失效 / 目标不存在 / 请求非法：确定未送达，重试也没用。
	if reason, ok := matchPermanentDeliveryError(lower); ok {
		return DeliveryOutcome{Kind: DeliveryFailedDefinite, Reason: reason, Retryable: false}
	}
	// ⑤ 限流 / 5xx / 网络抖动：确定未送达，可以稍后重试。
	if reason, ok := matchTransientDeliveryError(lower); ok {
		return DeliveryOutcome{Kind: DeliveryFailedDefinite, Reason: reason, Retryable: true}
	}
	// ⑥ 未知错误：**fail closed** —— 不确定就不重发。
	return DeliveryOutcome{Kind: DeliveryFailedAmbiguous, Reason: DeliveryReasonUnknown, Retryable: false}
}

// isTimeoutDeliveryError 判断错误是否属于超时类。
func isTimeoutDeliveryError(err error, lowerText string) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// 错误类型名里带 timeout（Hermes 的做法：看异常类名）。
	if strings.Contains(strings.ToLower(fmt.Sprintf("%T", err)), "timeout") {
		return true
	}
	return deliveryTimeoutRE.MatchString(lowerText)
}

// matchPermanentDeliveryError 匹配"确定未送达、重试也没用"的错误，返回分类标签。
func matchPermanentDeliveryError(lowerText string) (string, bool) {
	switch {
	case deliveryAuthRE.MatchString(lowerText):
		return DeliveryReasonAuth, true
	case deliveryNotFoundRE.MatchString(lowerText):
		return DeliveryReasonNotFound, true
	case deliveryInvalidRE.MatchString(lowerText):
		return DeliveryReasonInvalid, true
	}
	if m := deliveryStatusCodeRE.FindStringSubmatch(lowerText); m != nil && deliveryPermanentStatusCodes[m[1]] {
		return DeliveryReasonInvalid, true
	}
	return "", false
}

// matchTransientDeliveryError 匹配"确定未送达、可以稍后重试"的错误，返回分类标签。
func matchTransientDeliveryError(lowerText string) (string, bool) {
	switch {
	case deliveryRateLimitRE.MatchString(lowerText):
		return DeliveryReasonRateLimited, true
	case deliveryServerRE.MatchString(lowerText):
		return DeliveryReasonServerError, true
	case deliveryNetworkRE.MatchString(lowerText):
		return DeliveryReasonNetwork, true
	}
	if m := deliveryStatusCodeRE.FindStringSubmatch(lowerText); m != nil && deliveryTransientStatusCodes[m[1]] {
		if m[1] == "429" {
			return DeliveryReasonRateLimited, true
		}
		return DeliveryReasonServerError, true
	}
	return "", false
}
