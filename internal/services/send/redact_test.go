package sendservice

// 本文件验证"投递错误文本脱敏"的**出口**：投递失败时，
// 对外返回的错误文本与写进日志的文本都已经脱敏 ——
// 钉住的是出口，不是脱敏函数本身。
//
// 脱敏**实现**与它的表驱动测试已经搬到 internal/contracts（横切关注点，
// 三层共用一份实现）；sendservice.RedactSensitive 只是转发。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/common/logger"
)

// TestSendErrorPathRedactsBeforeLoggingAndReturning 验证投递失败时，
// **对外拿到的错误文本**与**写进日志的文本**都已经脱敏 ——
// 钉住的是出口，不是纯函数本身。
func TestSendErrorPathRedactsBeforeLoggingAndReturning(t *testing.T) {
	const secret = "sk-super-secret-value"
	rawErr := errors.New("failed to call https://api.example.com/v1?api_key=" + secret +
		" Authorization: Bearer " + secret)

	// 捕获日志内容（订阅所有日志条目）。
	var logs []string
	unsubscribe := logger.Subscribe(func(e logger.Entry) {
		logs = append(logs, e.Message)
	})
	defer unsubscribe()

	sender := &fakeSender{err: rawErr}
	svc := NewService(sender, nil, 100)

	res, err := svc.SendText(context.Background(), "hello", SendOptions{StreamID: "s1"})
	require.Error(t, err)
	// 失败时也返回结果（Sent=false），这样结构化的投递结果拿得到。
	require.NotNil(t, res)
	assert.False(t, res.Sent)

	// 1) 对外返回的错误文本必须已脱敏。
	assert.NotContains(t, err.Error(), secret, "对外错误文本不得含凭据原文")
	assert.Contains(t, err.Error(), RedactedPlaceholder, "对外错误文本必须含脱敏占位符")
	assert.Contains(t, err.Error(), "api_key="+RedactedPlaceholder, "键名必须保留、值必须打码")

	// 2) 错误链仍然可用（errors.Is 行为不变）。
	assert.ErrorIs(t, err, rawErr, "脱敏不得破坏错误链")

	// 3) 写进日志的文本同样必须已脱敏。
	require.NotEmpty(t, logs, "应当有一条投递失败日志")
	joined := strings.Join(logs, "\n")
	assert.NotContains(t, joined, secret, "日志不得含凭据原文")
	assert.Contains(t, joined, RedactedPlaceholder, "日志必须含脱敏占位符")
}
