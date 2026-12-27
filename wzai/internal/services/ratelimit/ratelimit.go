// Package ratelimit 提供基于令牌桶的速率限制器。
//
// 对应 Python 版 src/services/send_service.py 中的发送速率控制：
// 麦麦发送消息前需要模拟打字延迟，且不能在短时间内发送过多消息。
// 这里抽象出独立的速率限制器，便于单元测试。
package ratelimit

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrNoRefill 表示限流器没有补充速率，Wait 无法等到令牌。
//
// 补充速率为 0（或负数）时令牌永远不会增加，等待时长算出来是
// 无穷大 / 负数 —— time.After 会立刻返回，于是 Wait 变成**空转忙等**，
// 100% CPU 烧到 ctx 被取消为止。直接报错更诚实。
var ErrNoRefill = errors.New("ratelimit: 补充速率为 0，无法等待令牌")

// Limiter 是令牌桶速率限制器。
type Limiter struct {
	mu         sync.Mutex
	tokens     float64   // 当前令牌数
	maxTokens  float64   // 最大令牌数
	refillRate float64   // 每秒补充令牌数
	lastRefill time.Time // 上次补充时间
}

// NewLimiter 创建速率限制器。
//   - maxTokens: 桶容量（突发上限）
//   - refillPerSec: 每秒补充的令牌数
func NewLimiter(maxTokens float64, refillPerSec float64) *Limiter {
	return &Limiter{
		tokens:     maxTokens,
		maxTokens:  maxTokens,
		refillRate: refillPerSec,
		lastRefill: time.Now(),
	}
}

// refill 补充令牌（调用前需持锁）。
func (l *Limiter) refill() {
	now := time.Now()
	elapsed := now.Sub(l.lastRefill).Seconds()
	if elapsed <= 0 {
		return
	}
	l.tokens += elapsed * l.refillRate
	if l.tokens > l.maxTokens {
		l.tokens = l.maxTokens
	}
	l.lastRefill = now
}

// Allow 尝试获取一个令牌，立即返回是否成功。
func (l *Limiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refill()
	if l.tokens >= 1 {
		l.tokens -= 1
		return true
	}
	return false
}

// Wait 阻塞直到获取一个令牌或 ctx 取消。
func (l *Limiter) Wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		l.refill()
		if l.tokens >= 1 {
			l.tokens -= 1
			l.mu.Unlock()
			return nil
		}
		// 没有补充速率就永远等不到令牌：直接报错，
		// 否则等待时长会算成无穷大/负数 → time.After 立刻返回 → 空转忙等。
		if l.refillRate <= 0 {
			l.mu.Unlock()
			return ErrNoRefill
		}
		// 计算需要等待的时间。
		needed := 1 - l.tokens
		wait := time.Duration(needed / l.refillRate * float64(time.Second))
		l.mu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Tokens 返回当前可用令牌数（近似值）。
func (l *Limiter) Tokens() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refill()
	return l.tokens
}

// TypingDelay 计算模拟打字延迟时长，对应 Python 版 calculate_typing_time。
//   - 文本消息：按每字打字速度计算
//   - 表情包：固定短延迟
//   - 纯图片：固定短延迟
func TypingDelay(text string, isEmoji bool, isImage bool, charsPerSec float64) time.Duration {
	if charsPerSec <= 0 {
		charsPerSec = 10
	}
	if isEmoji {
		return 800 * time.Millisecond
	}
	if isImage {
		return 1200 * time.Millisecond
	}
	runeCount := len([]rune(text))
	if runeCount == 0 {
		return 500 * time.Millisecond
	}
	delay := time.Duration(float64(runeCount) / charsPerSec * float64(time.Second))
	// 最小 500ms，最大 8s。
	if delay < 500*time.Millisecond {
		delay = 500 * time.Millisecond
	}
	if delay > 8*time.Second {
		delay = 8 * time.Second
	}
	return delay
}

// SplitResponse 把长文本按句子边界拆分为多条消息，对应 Python 版 response_splitter。
//   - maxLength: 单条最大字符数
//   - maxSplitNum: 最大拆分数
func SplitResponse(text string, maxLength int, maxSplitNum int) []string {
	if maxLength <= 0 {
		maxLength = 100
	}
	if maxSplitNum <= 0 {
		maxSplitNum = 5
	}
	text = trimSpace(text)
	if text == "" {
		return nil
	}
	if len([]rune(text)) <= maxLength {
		return []string{text}
	}

	// 按句子终止符切分。
	sentences := splitSentences(text)
	var parts []string
	current := ""
	for _, s := range sentences {
		s = trimSpace(s)
		if s == "" {
			continue
		}
		if len(parts) >= maxSplitNum {
			// 达到拆分数上限：剩下的内容**继续并入当前段**（允许这一段超长），
			// 不能直接 break —— 那会把后面的句子整段丢掉，
			// 用户看到的回复就少了结尾。
			if current != "" {
				current += s
			} else {
				current = s
			}
			continue
		}
		if len([]rune(current))+len([]rune(s)) <= maxLength {
			if current != "" {
				current += " "
			}
			current += s
			continue
		}
		if current != "" {
			parts = append(parts, current)
		}
		// 单句超长则硬截断。
		if len([]rune(s)) > maxLength {
			runes := []rune(s)
			for len(runes) > maxLength {
				parts = append(parts, string(runes[:maxLength]))
				runes = runes[maxLength:]
				if len(parts) >= maxSplitNum-1 {
					// 拆分数用完了：剩下的字**不能丢**，
					// 留给当前段（最后会并进最后一段）。
					break
				}
			}
			current = string(runes)
		} else {
			current = s
		}
	}
	if current != "" {
		parts = append(parts, current)
	}
	if len(parts) > maxSplitNum {
		// 不能直接截断 —— 那会把最后几段**丢掉**，
		// 用户看到的回复就少了结尾（内容静默丢失）。
		// 正确做法：把多出来的内容并入最后一段。
		tail := ""
		for _, extra := range parts[maxSplitNum-1:] {
			tail += extra
		}
		parts = parts[:maxSplitNum]
		parts[maxSplitNum-1] = tail
	}
	return parts
}

// sentencePattern 匹配句子终止符。
// 包含中文句末标点（。！？；）、换行、英文句末标点。
// var sentencePattern = regexp.MustCompile(`[^。！？；\n!?]+[。！？；\n!?]*`)

// splitSentences 按句子终止符切分文本。
func splitSentences(text string) []string {
	var parts []string
	current := stringsBuilder{}
	for _, r := range text {
		current.writeRune(r)
		if r == '。' || r == '！' || r == '？' || r == '；' || r == '\n' || r == '!' || r == '?' {
			parts = append(parts, current.string())
			current = stringsBuilder{}
		}
	}
	if s := current.string(); s != "" {
		parts = append(parts, s)
	}
	return parts
}

// trimSpace 去除首尾空白。
func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

// stringsBuilder 是简易字符串构建器，避免导入额外包。
type stringsBuilder struct {
	runes []rune
}

func (b *stringsBuilder) writeRune(r rune) { b.runes = append(b.runes, r) }
func (b *stringsBuilder) string() string   { return string(b.runes) }
