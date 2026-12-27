package mcp

// 本文件实现 MCP sampling（服务端反向请求宿主大模型）的两道限制。
//
// 为什么需要：MCP 服务器是**第三方进程**，而 sampling/createMessage 是它
// 让**宿主**去花钱的通道。如果照单全收，一个第三方服务器就能：
//   - 无限次触发宿主模型调用（放大宿主的 token 花费）；
//   - 每次都指定一个极大的 maxTokens，让单次调用烧掉尽可能多的 token。
//
// 参考实现（Hermes tools/mcp_tool_sampling.py）的口径是：
//   - max_rpm=10（60 秒滑动窗口）、timeout=30、max_tokens_cap=4096、
//     max_tool_rounds=5；
// 这里对齐其中最关键的两条：**每分钟请求数**与**单次 token 上限**。

import (
	"sync"
	"time"
)

const (
	// DefaultSamplingMaxTokens 是单次采样请求允许的最大 token 数。
	//
	// 服务端给的 MaxTokens 只能当作"请求"，不能当作"授权" —— 超出一律夹到本上限。
	DefaultSamplingMaxTokens = 4096

	// DefaultSamplingRequestsPerMinute 是每分钟允许的采样请求数。
	DefaultSamplingRequestsPerMinute = 10

	// DefaultSamplingRateLimitWindow 是限流滑动窗口的长度。
	DefaultSamplingRateLimitWindow = time.Minute
)

// SamplingLimiter 是采样请求的限流器（滑动窗口）。
//
// 语义：窗口内已经放过 limit 次请求后，新的请求被拒绝（而不是排队等待）——
// 采样是**宿主主动花钱**的通道，宁可拒掉也不能堆积。
//
// 线程安全：并发采样请求共用一个限流器。
type SamplingLimiter struct {
	mu       sync.Mutex
	limit    int
	window   time.Duration
	requests []time.Time
	// now 可注入（测试用），默认 time.Now。
	now func() time.Time
}

// NewSamplingLimiter 创建限流器。
//
// limit <= 0 时用 DefaultSamplingRequestsPerMinute；
// window <= 0 时用 DefaultSamplingRateLimitWindow。
func NewSamplingLimiter(limit int, window time.Duration) *SamplingLimiter {
	if limit <= 0 {
		limit = DefaultSamplingRequestsPerMinute
	}
	if window <= 0 {
		window = DefaultSamplingRateLimitWindow
	}
	return &SamplingLimiter{
		limit:  limit,
		window: window,
		now:    time.Now,
	}
}

// Limit 返回窗口内允许的请求数。
func (l *SamplingLimiter) Limit() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

// Window 返回滑动窗口长度。
func (l *SamplingLimiter) Window() time.Duration {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.window
}

// Allow 记录一次请求；窗口内配额用尽时返回 false（本次请求被拒绝）。
func (l *SamplingLimiter) Allow() bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	now := l.now()
	l.mu.Unlock()
	return l.AllowAt(now)
}

// AllowAt 在指定时刻记录一次请求（测试与可重放时间线用）。
func (l *SamplingLimiter) AllowAt(now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	// 先把窗口外的旧记录丢掉（滑动窗口）。
	cutoff := now.Add(-l.window)
	kept := l.requests[:0]
	for _, ts := range l.requests {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	l.requests = kept

	if len(l.requests) >= l.limit {
		return false
	}
	l.requests = append(l.requests, now)
	return true
}

// ClampSamplingMaxTokens 把服务端给的 token 上限夹到宿主允许的范围。
//
//   - requested <= 0：服务端没要求 → 用上限值作为默认值；
//   - requested > limit：超限 → 夹到 limit；
//   - 其余：原样透传。
//
// limit <= 0 时用 DefaultSamplingMaxTokens。
func ClampSamplingMaxTokens(requested, limit int) int {
	if limit <= 0 {
		limit = DefaultSamplingMaxTokens
	}
	if requested <= 0 {
		return limit
	}
	if requested > limit {
		return limit
	}
	return requested
}
