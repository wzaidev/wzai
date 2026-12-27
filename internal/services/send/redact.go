package sendservice

// 本文件是投递层的**脱敏出口**：
//
//   - 脱敏**实现**住在 internal/contracts（横切关注点：凭据不能进日志/模型上下文；
//     IO 层 platformio 也要用，不能让它反向依赖服务层）——
//     这里只做转发，已有调用点（sendservice.RedactSensitive）一个都不用改；
//   - redactedError / newRedactedError **留在投递层**：它是投递层的出口形状
//     （对外文本已脱敏，但原始错误链保留，errors.Is / errors.As 仍然可用）。

import (
	"github.com/maibot/maibot/internal/contracts"
)

// RedactedPlaceholder 是脱敏后替换凭据值的占位符（转发自 internal/contracts）。
const RedactedPlaceholder = contracts.RedactedPlaceholder

// RedactSensitive 对文本里的凭据做脱敏，返回可安全写日志/上抛的文本。
//
// 这是共享脱敏函数的转发（实现见 internal/contracts/redact.go）。
func RedactSensitive(s string) string { return contracts.RedactSensitive(s) }

// redactedError 是一个**对外文本已脱敏**、但仍保留原始错误链的错误。
//
// 上层用 errors.Is / errors.As 判断错误类型（例如 context.DeadlineExceeded）
// 的行为保持不变，而 Error() 返回的是脱敏后的文本。
type redactedError struct {
	msg   string
	cause error
}

// Error 返回脱敏后的错误文本。
func (e *redactedError) Error() string { return e.msg }

// Unwrap 返回原始错误，保留错误链。
func (e *redactedError) Unwrap() error { return e.cause }

// newRedactedError 构造一个脱敏后的错误（保留原始错误链）。
func newRedactedError(msg string, cause error) error {
	return &redactedError{msg: msg, cause: cause}
}
