package memoryflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errForced = errors.New("模拟摘要模型失败")

// 本文件钉住聊天摘要从“空转触发”到“真实正文写回”的关键边界：
// 成功才写非空正文、无增量不写空记录、失败保留窗口待重试。

// TestChatSummaryWritesGeneratedBody 验证生成器返回的正文真正进入 metadata.summary。
func TestChatSummaryWritesGeneratedBody(t *testing.T) {
	kernel := &fakeKernel{}
	generator := &fakeSummaryGenerator{body: "小明计划前往杭州"}
	svc := NewChatSummaryWriteback(kernel, 8, 2)
	svc.SetSummaryGenerator(generator)
	endTime := time.Now()

	require.NoError(t, svc.handleTask(context.Background(), summaryTask{
		sessionID:   "sess-1",
		userID:      "u1",
		groupID:     "g1",
		messageTime: endTime,
	}))
	require.NoError(t, svc.handleTask(context.Background(), summaryTask{
		sessionID:   "sess-1",
		userID:      "u1",
		groupID:     "g1",
		messageTime: endTime,
	}))

	meta := kernel.summaryMetadata()
	require.Len(t, meta, 1)
	assert.Equal(t, "小明计划前往杭州", meta[0]["summary"])
	assert.Equal(t, 2, meta[0]["trigger_message_count"])
	assert.Equal(t, endTime, meta[0]["timestamp"])
	assert.Equal(t, 1, generator.callCount())
	assert.Equal(t, "sess-1", generator.lastCall().sessionID)
	assert.Equal(t, 2, generator.lastCall().messageLimit)
	assert.Equal(t, endTime, generator.lastCall().endTime)
	assert.Equal(t, 0, svc.summaryStateCount("sess-1"), "成功写回后窗口应清零")
}

// TestChatSummaryRejectsEmptyBody 验证“无增量”不制造空记忆，且窗口被正常清零。
func TestChatSummaryRejectsEmptyBody(t *testing.T) {
	kernel := &fakeKernel{}
	generator := &fakeSummaryGenerator{body: "   "}
	svc := NewChatSummaryWriteback(kernel, 8, 2)
	svc.SetSummaryGenerator(generator)
	endTime := time.Now()

	require.NoError(t, svc.handleTask(context.Background(), summaryTask{sessionID: "sess-1", messageTime: endTime}))
	require.NoError(t, svc.handleTask(context.Background(), summaryTask{sessionID: "sess-1", messageTime: endTime}))

	assert.Empty(t, kernel.summaryMetadata(), "空正文不得调用记忆内核")
	assert.Empty(t, kernel.summaries)
	assert.Equal(t, 1, generator.callCount())
	assert.Equal(t, 0, svc.summaryStateCount("sess-1"), "无增量也算处理成功，避免重复消耗模型")
}

// TestChatSummaryFailurePreservesWindowForRetry 验证失败不丢窗口，下一轮带计数重试。
func TestChatSummaryFailurePreservesWindowForRetry(t *testing.T) {
	kernel := &fakeKernel{}
	generator := &fakeSummaryGenerator{err: errForced}
	svc := NewChatSummaryWriteback(kernel, 8, 2)
	svc.SetSummaryGenerator(generator)
	endTime := time.Now()
	task := summaryTask{sessionID: "sess-1", messageTime: endTime}

	// 第一条只累计；到达阈值的那条触发生成失败。
	require.NoError(t, svc.handleTask(context.Background(), task))
	require.Error(t, svc.handleTask(context.Background(), task))
	assert.Empty(t, kernel.summaryMetadata())
	assert.Equal(t, 2, svc.summaryStateCount("sess-1"), "失败时不得提前清零待摘要窗口")

	generator.mu.Lock()
	generator.err = nil
	generator.body = "恢复后的摘要正文"
	generator.mu.Unlock()
	require.NoError(t, svc.handleTask(context.Background(), task))

	meta := kernel.summaryMetadata()
	require.Len(t, meta, 1)
	assert.Equal(t, "恢复后的摘要正文", meta[0]["summary"])
	assert.Equal(t, 3, meta[0]["trigger_message_count"], "重试窗口应包含失败前的两条消息")
	assert.Equal(t, 0, svc.summaryStateCount("sess-1"))
}

// TestChatSummaryWithoutGeneratorFailsClosed 验证装配缺失时不再静默写空记录。
func TestChatSummaryWithoutGeneratorFailsClosed(t *testing.T) {
	kernel := &fakeKernel{}
	svc := NewChatSummaryWriteback(kernel, 8, 2)
	// 第一条只是累计；达到阈值的那一条才必须 fail closed。
	require.NoError(t, svc.handleTask(context.Background(), summaryTask{sessionID: "sess-1"}))
	err := svc.handleTask(context.Background(), summaryTask{sessionID: "sess-1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未配置摘要生成器")
	assert.Empty(t, kernel.summaryMetadata())
	assert.Equal(t, 2, svc.summaryStateCount("sess-1"))
}

// TestChatSummaryExternalIDStaysUniqueAfterFailedAttempt 验证失败重试不会复用 externalID。
func TestChatSummaryExternalIDStaysUniqueAfterFailedAttempt(t *testing.T) {
	kernel := &fakeKernel{}
	generator := &fakeSummaryGenerator{body: strings.Repeat("正文", 1)}
	svc := NewChatSummaryWriteback(kernel, 8, 1)
	svc.SetSummaryGenerator(generator)
	task := summaryTask{sessionID: "sess-1"}

	require.NoError(t, svc.handleTask(context.Background(), task))
	generator.mu.Lock()
	generator.err = errForced
	generator.body = ""
	generator.mu.Unlock()
	require.Error(t, svc.handleTask(context.Background(), task))
	generator.mu.Lock()
	generator.err = nil
	generator.body = "第二次正文"
	generator.mu.Unlock()
	require.NoError(t, svc.handleTask(context.Background(), task))

	require.Len(t, kernel.extIDs, 2)
	assert.NotEqual(t, kernel.extIDs[0], kernel.extIDs[1], "失败后第二次成功不能复用第一次的 externalID")
}
