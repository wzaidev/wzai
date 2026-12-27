package ratelimit

// 限流器与长文本拆分的边界回归测试（ratelimit.go）。
//
// 两个不变量：
//  1. 补充速率为 0 时 Wait 必须**报错**，不能空转忙等；
//  2. 拆分后的各段拼起来必须包含原文 —— 不能因为「超过最大拆分数」
//     就把回复的结尾悄悄丢掉。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWaitWithoutRefillReturnsError 验证没有补充速率时 Wait 报错而不是忙等。
//
// 补充速率为 0 时令牌永远不会增加，等待时长算出来是无穷大 ——
// time.After 会立刻返回，于是 Wait 变成 100% CPU 的空转循环，
// 直到 ctx 被取消。必须直接报错。
func TestWaitWithoutRefillReturnsError(t *testing.T) {
	l := NewLimiter(0, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	err := l.Wait(ctx)
	require.Error(t, err, "补充速率为 0 时应报错")
	assert.ErrorIs(t, err, ErrNoRefill)
	assert.Less(t, time.Since(start), time.Second, "应立即返回，而不是空转")
}

// TestWaitNegativeRefillReturnsError 验证负的补充速率同样报错。
func TestWaitNegativeRefillReturnsError(t *testing.T) {
	// 桶里必须没有令牌，否则 Wait 会立刻拿到一个直接返回。
	l := NewLimiter(0, -1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := l.Wait(ctx)
	assert.ErrorIs(t, err, ErrNoRefill)
}

// TestWaitSucceedsWithRefill 验证有补充速率时 Wait 能拿到令牌。
func TestWaitSucceedsWithRefill(t *testing.T) {
	l := NewLimiter(1, 100) // 每秒 100 个令牌
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	assert.True(t, l.Allow(), "第一个令牌应立即拿到")
	require.NoError(t, l.Wait(ctx))
}

// TestSplitResponsePreservesContent 验证拆分不丢内容。
//
// 超过最大拆分数时，旧实现直接 `parts[:maxSplitNum]` ——
// 结尾的几段被**静默丢掉**，用户看到的回复少了尾巴。
func TestSplitResponsePreservesContent(t *testing.T) {
	text := "一。二。三。四。五。六。七。八。九。"
	parts := SplitResponse(text, 5, 3)

	require.LessOrEqual(t, len(parts), 3, "不应超过最大拆分数")
	require.NotEmpty(t, parts)

	joined := strings.Join(parts, "")
	for _, sentence := range []string{"一。", "二。", "三。", "四。", "五。", "六。", "七。", "八。", "九。"} {
		assert.Contains(t, joined, sentence, "拆分后不能丢掉任何一句")
	}
}

// TestSplitResponseSingleOversizedSentence 验证单句超长时内容仍完整。
func TestSplitResponseSingleOversizedSentence(t *testing.T) {
	long := strings.Repeat("甲", 120)
	parts := SplitResponse(long, 50, 3)

	require.NotEmpty(t, parts)
	joined := strings.Join(parts, "")
	assert.Equal(t, len([]rune(long)), len([]rune(joined)), "内容长度不应变化")
}

// TestSplitResponseWithinLimitKeepsText 验证未超限时原样返回。
func TestSplitResponseWithinLimitKeepsText(t *testing.T) {
	text := "短文本。"
	parts := SplitResponse(text, 100, 5)
	require.Len(t, parts, 1)
	assert.Equal(t, text, parts[0])
}
