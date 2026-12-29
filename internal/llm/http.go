package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// parseRetryAfter 解析 Retry-After（秒/HTTP-date）、Retry-After-Ms 与
// x-ratelimit-reset-*（如 1s / 6m0s / unix 时间戳）响应头。
func parseRetryAfter(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if d, ok := parseRetryAfterValue(v, now); ok {
			return d
		}
	}
	if v := strings.TrimSpace(h.Get("Retry-After-Ms")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && f < 1e12 {
			return time.Duration(f * float64(time.Millisecond))
		}
	}
	var best time.Duration
	for k, vals := range h {
		lk := strings.ToLower(k)
		if !strings.HasPrefix(lk, "x-ratelimit-reset") {
			continue
		}
		for _, v := range vals {
			if d, ok := parseResetDuration(v, now); ok && d > best {
				best = d
			}
		}
	}
	return best
}

func parseRetryAfterValue(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		if f <= 0 {
			return 0, true
		}
		if f > 24*3600 {
			f = 24 * 3600
		}
		return time.Duration(f * float64(time.Second)), true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func parseResetDuration(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if d, err := time.ParseDuration(v); err == nil {
		if d < 0 {
			return 0, true
		}
		return d, true
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		if f <= 0 {
			return 0, true
		}
		if f >= 1e9 { // unix epoch seconds
			sec := int64(f)
			nsec := int64((f - float64(sec)) * 1e9)
			d := time.Unix(sec, nsec).Sub(now)
			if d < 0 {
				d = 0
			}
			return d, true
		}
		return time.Duration(f * float64(time.Second)), true
	}
	return 0, false
}

// newHTTPStatusError 把 HTTP 错误状态映射为带重试提示的 *Error。
func newHTTPStatusError(provider string, status int, h http.Header, body []byte) *Error {
	return &Error{
		Kind:       classifyStatus(status),
		Provider:   provider,
		StatusCode: status,
		Message:    truncateBody(body),
		RetryAfter: parseRetryAfter(h, time.Now()),
	}
}

// isKeyLevelStatus 判断状态码是否属于「换一个 key 可能成功」的密钥级错误。
func isKeyLevelStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden,
		http.StatusTooManyRequests, 529:
		return true
	default:
		return false
	}
}

func isKeyLevelError(err error) bool {
	var llmErr *Error
	if !errors.As(err, &llmErr) {
		return false
	}
	if llmErr.StatusCode != 0 {
		return isKeyLevelStatus(llmErr.StatusCode)
	}
	switch llmErr.Kind {
	case ErrAuth, ErrRateLimit, ErrOverloaded:
		return true
	default:
		return false
	}
}

func ctxError(provider string, ctxErr error) *Error {
	if errors.Is(ctxErr, context.Canceled) {
		return &Error{Kind: ErrCanceled, Provider: provider, Message: "请求被取消", Err: ctxErr}
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return &Error{Kind: ErrTimeout, Provider: provider, Message: "请求超时", Err: ctxErr}
	}
	return &Error{Kind: ErrNetwork, Provider: provider, Message: "请求失败", Err: ctxErr}
}

// keyRequestBuilder 用指定密钥构造一次 HTTP 请求（每次换 key 都重建请求体）。
type keyRequestBuilder func(ctx context.Context, key string) (*http.Request, error)

// doHTTPWithKeyRotation 在密钥级错误时自动换池中下一个密钥重试，
// 最多尝试 len(keys) 次；非密钥级错误不换 key。
//
// 返回 2xx 响应及其使用的密钥索引；调用方负责关闭 Body，并在流/读取成功后
// 调用 pool.MarkSuccess。错误路径已负责消费并关闭响应体。
type httpErrorParser func(provider string, status int, h http.Header, body []byte) *Error

func doHTTPWithKeyRotation(
	ctx context.Context,
	provider config.APIProvider,
	hc *http.Client,
	pool *KeyPool,
	build keyRequestBuilder,
) (*http.Response, int, error) {
	return doHTTPWithKeyRotationParse(ctx, provider, hc, pool, build, newHTTPStatusError)
}

func doHTTPWithKeyRotationParse(
	ctx context.Context,
	provider config.APIProvider,
	hc *http.Client,
	pool *KeyPool,
	build keyRequestBuilder,
	parseErr httpErrorParser,
) (*http.Response, int, error) {
	if parseErr == nil {
		parseErr = newHTTPStatusError
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	if pool == nil {
		pool = newProviderKeyPool(provider)
	}
	attempts := pool.Count()
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := ctx.Err(); err != nil {
			return nil, -1, ctxError(provider.Name, err)
		}
		idx, key, retryAfter, ok := pool.Acquire()
		if !ok {
			return nil, -1, &Error{
				Kind:       ErrRateLimit,
				Provider:   provider.Name,
				Message:    "所有 API key 均处于冷却中",
				RetryAfter: retryAfter,
			}
		}
		req, err := build(ctx, key)
		if err != nil {
			return nil, -1, &Error{Kind: ErrBadRequest, Provider: provider.Name, Message: "构造请求失败", Err: err}
		}
		resp, err := hc.Do(req)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, -1, ctxError(provider.Name, ctxErr)
			}
			if errors.Is(err, context.Canceled) {
				return nil, -1, &Error{Kind: ErrCanceled, Provider: provider.Name, Message: "请求被取消", Err: err}
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, -1, &Error{Kind: ErrTimeout, Provider: provider.Name, Message: "请求超时", Err: err}
			}
			return nil, -1, &Error{Kind: ErrNetwork, Provider: provider.Name, Message: "请求失败", Err: err}
		}
		if resp.StatusCode >= 400 {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			llmErr := parseErr(provider.Name, resp.StatusCode, resp.Header, body)
			if isKeyLevelStatus(resp.StatusCode) {
				cooldown := llmErr.RetryAfter
				if cooldown <= 0 {
					cooldown = pool.DefaultCooldown()
				}
				pool.MarkFailure(idx, cooldown)
				lastErr = llmErr
				if i < attempts-1 {
					continue
				}
			}
			return nil, -1, llmErr
		}
		return resp, idx, nil
	}
	if lastErr != nil {
		return nil, -1, lastErr
	}
	return nil, -1, &Error{Kind: ErrUnknown, Provider: provider.Name, Message: "请求失败"}
}

// doBufferedRequest 读取完整响应体并维护密钥池的成功状态。
func doBufferedRequest(
	ctx context.Context,
	provider config.APIProvider,
	hc *http.Client,
	pool *KeyPool,
	build keyRequestBuilder,
) ([]byte, error) {
	return doBufferedRequestParse(ctx, provider, hc, pool, build, newHTTPStatusError)
}

func doBufferedRequestParse(
	ctx context.Context,
	provider config.APIProvider,
	hc *http.Client,
	pool *KeyPool,
	build keyRequestBuilder,
	parseErr httpErrorParser,
) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resp, idx, err := doHTTPWithKeyRotationParse(ctx, provider, hc, pool, build, parseErr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxError(provider.Name, ctxErr)
		}
		if errors.Is(err, context.Canceled) {
			return nil, &Error{Kind: ErrCanceled, Provider: provider.Name, Message: "读取响应被取消", Err: err}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &Error{Kind: ErrTimeout, Provider: provider.Name, Message: "读取响应超时", Err: err}
		}
		return nil, &Error{Kind: ErrNetwork, Provider: provider.Name, Message: "读取响应失败", Err: err}
	}
	if pool != nil {
		pool.MarkSuccess(idx)
	}
	return body, nil
}
