package maisaka

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/contracts"
)

// TestFormatDeliveryFailureForModel 验证模型能区分可重试、永久失败、未知结果与部分投递。
func TestFormatDeliveryFailureForModel(t *testing.T) {
	cases := []struct {
		name       string
		outcome    contracts.DeliveryOutcome
		contains   []string
		notContain []string
	}{
		{
			name: "限流且确定未送达",
			outcome: contracts.DeliveryOutcome{
				Kind: contracts.DeliveryFailedDefinite, Reason: contracts.DeliveryReasonRateLimited, Retryable: true,
			},
			contains:   []string{"确定未送达", "可稍后重试一次"},
			notContain: []string{"可能已经送达"},
		},
		{
			name: "鉴权失败禁止重试",
			outcome: contracts.DeliveryOutcome{
				Kind: contracts.DeliveryFailedDefinite, Reason: contracts.DeliveryReasonAuth, Retryable: false,
			},
			contains: []string{"确定未送达", "禁止自动重发", "不是暂时性错误"},
		},
		{
			name: "结果不确定禁止重发",
			outcome: contracts.DeliveryOutcome{
				Kind: contracts.DeliveryFailedAmbiguous, Reason: contracts.DeliveryReasonTimeout, Retryable: true,
			},
			contains: []string{"可能已经送达", "禁止自动重发", "保留当前去重占位"},
		},
		{
			name: "部分送达报告分段进度",
			outcome: contracts.DeliveryOutcome{
				Kind: contracts.DeliveryFailedDefinite, Reason: contracts.DeliveryReasonRateLimited,
				Retryable: false, Segments: 1, Total: 2,
			},
			contains: []string{"已送达 1/2 段", "禁止自动重发", "已送达部分禁止重复发送"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			feedback := formatDeliveryFailureForModel(tc.outcome)
			for _, text := range tc.contains {
				assert.Contains(t, feedback, text)
			}
			for _, text := range tc.notContain {
				assert.NotContains(t, feedback, text)
			}
		})
	}
}

// TestRunCycleDeliveryFailureReachesNextTurn 验证失败进入下一轮模型历史，
// 并且原始错误里的凭据不会随回执进入上下文。
func TestRunCycleDeliveryFailureReachesNextTurn(t *testing.T) {
	var logs bytes.Buffer
	logger.SetConsoleWriter(&logs)
	t.Cleanup(func() { logger.SetConsoleWriter(os.Stdout) })
	h := newRunCycleHarness(t, []string{
		runCycleTextResponse("第一条回复"),
		runCycleTextResponse("后续回复"),
	})
	h.sender.setError(&contracts.DeliveryError{
		Outcome: contracts.DeliveryOutcome{
			Kind: contracts.DeliveryFailedDefinite, Reason: contracts.DeliveryReasonRateLimited, Retryable: true,
		},
		Err: errors.New("429 too many requests; api_key=SECRET-NEVER-MODEL"),
	})

	require.NoError(t, h.engine.RunCycle(context.Background(), runCyclePendingMessage("在吗")))
	assert.Equal(t, 1, h.sender.count())
	assert.Equal(t, 1, h.rt.PendingToolResultCount(), "失败必须进入 reply 延迟队列")

	// 下一轮开始时会消费该队列并注入历史；允许第二次正常发送，不触发自动重发逻辑。
	h.sender.setError(nil)
	require.NoError(t, h.engine.RunCycle(context.Background(), runCyclePendingMessage("继续")))
	assert.Equal(t, 0, h.rt.PendingToolResultCount())

	var feedback string
	for _, msg := range h.rt.chatHistory {
		text := msg.ProcessedPlainText()
		if strings.Contains(text, "[reply 投递结果]") {
			feedback = text
			break
		}
	}
	require.NotEmpty(t, feedback, "下一轮模型历史必须包含投递失败回执")
	assert.Contains(t, feedback, "确定未送达")
	assert.Contains(t, feedback, "可稍后重试一次")
	assert.NotContains(t, feedback, "SECRET-NEVER-MODEL", "平台原始错误/凭据不得进入模型上下文")
	assert.NotContains(t, logs.String(), "SECRET-NEVER-MODEL", "投递错误进入日志前也必须脱敏")
}

// TestRunCycleAmbiguousDeliveryKeepsDedupGuard 验证可能已送达时再次执行也不会重复投递。
func TestRunCycleAmbiguousDeliveryKeepsDedupGuard(t *testing.T) {
	h := newRunCycleHarness(t, []string{
		runCycleTextResponse("只应尝试一次"),
		runCycleTextResponse("重放也不应再发"),
	})
	h.sender.setError(&contracts.DeliveryError{
		Outcome: contracts.DeliveryOutcome{
			Kind: contracts.DeliveryFailedAmbiguous, Reason: contracts.DeliveryReasonTimeout, Retryable: true,
		},
		Err: errors.New("deadline exceeded"),
	})

	require.NoError(t, h.engine.RunCycle(context.Background(), runCyclePendingMessage("在吗")))
	require.NoError(t, h.engine.RunCycle(context.Background(), runCyclePendingMessage("在吗")))
	assert.Equal(t, 1, h.sender.count(), "failed_ambiguous 必须保留去重占位，重放不得再次发送")
}
