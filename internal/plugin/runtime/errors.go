// Package runtime 的 RPC 错误码定义。
//
// 对应 Python 版 src/plugin_runtime/protocol/errors.py。
package runtime

import (
	"fmt"
)

// ErrorCode 是 RPC 错误码枚举，取值与 Python 版保持一致。
type ErrorCode string

// RPC 错误码常量。
const (
	CodeOK               ErrorCode = "OK"
	CodeUnknown          ErrorCode = "E_UNKNOWN"
	CodeTimeout          ErrorCode = "E_TIMEOUT"
	CodeBadPayload       ErrorCode = "E_BAD_PAYLOAD"
	CodeProtocolMismatch ErrorCode = "E_PROTOCOL_MISMATCH"
	CodeShuttingDown     ErrorCode = "E_SHUTTING_DOWN"
	CodeUnauthorized     ErrorCode = "E_UNAUTHORIZED"
	CodeMethodNotAllowed ErrorCode = "E_METHOD_NOT_ALLOWED"
	CodeBackPressure     ErrorCode = "E_BACK_PRESSURE"
	CodeHostOverloaded   ErrorCode = "E_HOST_OVERLOADED"
	CodePluginCrashed    ErrorCode = "E_PLUGIN_CRASHED"
	CodePluginNotFound   ErrorCode = "E_PLUGIN_NOT_FOUND"
	CodeReloadInProgress ErrorCode = "E_RELOAD_IN_PROGRESS"
	CodeCapabilityDenied ErrorCode = "E_CAPABILITY_DENIED"
	CodeCapabilityFailed ErrorCode = "E_CAPABILITY_FAILED"
)

// ErrorDetail 是信封 error 字段的结构。
type ErrorDetail struct {
	Code    ErrorCode      `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// Error 实现 error 接口。
func (e *ErrorDetail) Error() string { return fmt.Sprintf("[%s] %s", e.Code, e.Message) }

// RPCError 是一次 RPC 调用的错误，可携带错误码与明细。
type RPCError struct {
	Code    ErrorCode
	Message string
	Details map[string]any
}

// Error 实现 error 接口。
func (e *RPCError) Error() string { return fmt.Sprintf("[%s] %s", e.Code, e.Message) }

// NewRPCError 构造 RPC 错误；message 为空时退回错误码字符串。
func NewRPCError(code ErrorCode, message string, details map[string]any) *RPCError {
	if message == "" {
		message = string(code)
	}
	if details == nil {
		details = map[string]any{}
	}
	return &RPCError{Code: code, Message: message, Details: details}
}

// ToDict 转换为信封 error 字段结构。
func (e *RPCError) ToDict() *ErrorDetail {
	return &ErrorDetail{Code: e.Code, Message: e.Message, Details: e.Details}
}

// RPCErrorFromDict 从信封 error 字段恢复 RPC 错误。
func RPCErrorFromDict(d *ErrorDetail) *RPCError {
	if d == nil {
		return NewRPCError(CodeUnknown, "", nil)
	}
	return &RPCError{Code: d.Code, Message: d.Message, Details: d.Details}
}

// ShouldRecordCircuitFailure 判断该错误是否应计入插件熔断
// （超时与插件崩溃才计数，与 Python 版 EventDispatcher 一致）。
func ShouldRecordCircuitFailure(code ErrorCode) bool {
	return code == CodeTimeout || code == CodePluginCrashed
}
