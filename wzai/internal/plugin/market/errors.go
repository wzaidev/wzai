package market

import (
	"errors"
	"fmt"
)

// MarketError 是市场业务错误；由 HTTP 和 SDK 适配层各自映射传输错误。
// 对应 Python 版 src/plugin_market/errors.py。
type MarketError struct {
	StatusCode int
	Message    string
}

// Error 实现 error 接口。
func (e *MarketError) Error() string { return e.Message }

// NewMarketError 创建市场业务错误。
func NewMarketError(statusCode int, message string) *MarketError {
	return &MarketError{StatusCode: statusCode, Message: message}
}

// 常用构造器，便于调用点与 Python 版数值保持一致。
var (
	// ErrNotFound 表示目标插件不存在。
	ErrNotFound = func(msg string) *MarketError { return NewMarketError(404, msg) }
	// ErrConflict 表示匹配多个插件。
	ErrConflict = func(msg string) *MarketError { return NewMarketError(409, msg) }
	// ErrBadRequest 表示请求参数不合法。
	ErrBadRequest = func(msg string) *MarketError { return NewMarketError(400, msg) }
	// ErrBadGateway 表示上游服务不可用。
	ErrBadGateway = func(msg string) *MarketError { return NewMarketError(502, msg) }
)

// IsMarketError 判断错误是否（含包装）为市场业务错误。
func IsMarketError(err error) (*MarketError, bool) {
	var e *MarketError
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// wrapMarket 把错误包装为带状态码的市场错误（保留链）。
func wrapMarket(status int, format string, args ...any) *MarketError {
	return NewMarketError(status, fmt.Sprintf(format, args...))
}

// UpstreamError 表示上游 HTTP 服务返回的错误。
//
// 对应 Python 版 plugin_market 各模块中直接暴露的 urllib/httpx 网络异常：
// Go 版保留 URL、状态码与原始错误链，由调用方决定是否映射为 MarketError。
type UpstreamError struct {
	// URL 是请求地址。
	URL string
	// StatusCode 是上游 HTTP 状态码；网络层失败时为 0。
	StatusCode int
	// Body 是上游返回的错误正文（已按上限截断）。
	Body string
	// Err 是底层错误（保留链）。
	Err error
}

// Error 实现 error 接口。
func (e *UpstreamError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("上游请求失败: %s (HTTP %d)", e.URL, e.StatusCode)
	}
	if e.Err != nil {
		return fmt.Sprintf("上游请求失败: %s: %v", e.URL, e.Err)
	}
	return fmt.Sprintf("上游请求失败: %s", e.URL)
}

// Unwrap 返回底层错误，供 errors.Is/errors.As 使用。
func (e *UpstreamError) Unwrap() error { return e.Err }

// NewUpstreamError 创建上游错误；body 为空时使用底层错误描述。
func NewUpstreamError(url string, statusCode int, body string, err error) *UpstreamError {
	return &UpstreamError{URL: url, StatusCode: statusCode, Body: body, Err: err}
}

// AsUpstreamError 判断错误是否（含包装）为上游错误。
func AsUpstreamError(err error) (*UpstreamError, bool) {
	var upstream *UpstreamError
	if errors.As(err, &upstream) {
		return upstream, true
	}
	return nil, false
}
