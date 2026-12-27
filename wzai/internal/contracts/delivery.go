package contracts

// 本文件定义投递结果在**包边界**上的传递方式。
//
// 为什么要专门有一个类型：投递结果要跨过 `Sender.Send(...) (string, error)`
// 这种「只返回 error」的接口边界，而**只有 error 能跨过去** ——
// 所以结构化的投递结果必须**挂在 error 上**，否则它在 contracts 这一层就丢了
// （上层又变回「只看到一个光秃秃的 error，分不出确定没发与可能已发」）。
//
// 两侧的分工：
//   - **平台层**（internal/platformio）负责**分类**：把平台原始错误变成
//     Kind / Retryable / Reason，并用本类型包起来；
//   - **投递层**（internal/services/send）负责**出口形状**：补上分段进度
//     （Segments / Total），并在部分投递时把 Retryable 压成 false。
//
// 两边都只认这一个类型，所以分类器可以随时替换而不用改投递层。

import "errors"

// DeliveryError 是携带结构化投递结果的错误。
//
// 典型用法（平台层或投递层）：
//
//	var de *contracts.DeliveryError
//	if errors.As(err, &de) {
//	    // de.Outcome.Kind == contracts.DeliveryFailedAmbiguous ⇒ 可能已送达，禁止重发
//	}
type DeliveryError struct {
	// Outcome 是这次投递的结构化结果。
	Outcome DeliveryOutcome
	// Err 是原始错误（文本必须**已脱敏**：凭据不能进日志/模型上下文）。
	Err error
}

// Error 返回脱敏后的错误文本。
func (e *DeliveryError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Outcome.Reason
}

// Unwrap 返回原始错误，保留错误链（errors.Is / errors.As 仍然可用）。
func (e *DeliveryError) Unwrap() error { return e.Err }

// DeliveryOutcomeOf 从错误里取出结构化的投递结果。
//
// 错误不是投递错误时返回 false（调用方应当把它当成"未分类的失败"）。
func DeliveryOutcomeOf(err error) (DeliveryOutcome, bool) {
	if err == nil {
		return DeliveryOutcome{}, false
	}
	var de *DeliveryError
	if !errors.As(err, &de) {
		return DeliveryOutcome{}, false
	}
	return de.Outcome, true
}
