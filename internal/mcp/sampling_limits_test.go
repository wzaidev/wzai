package mcp

// 采样限流与 token 上限的测试。
//
// 关注点：MCP 服务器是第三方进程，它通过 sampling/createMessage 让**宿主**
// 去花钱。所以必须验证两件事：
//  1. 服务端给的 maxTokens 会被夹住（不能照单全收）；
//  2. 请求频率会被限流（窗口内允许的次数不受影响，超出的那次被明确拒绝）。

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// newSamplingBridgeForTest 造一个不依赖真实模型管理器的采样桥接。
//
// complete 记录每次实际发往宿主模型的请求（用于断言 token 上限）。
func newSamplingBridgeForTest(t *testing.T, limit int, captured *[]*llm.ChatRequest) *SamplingBridge {
	t.Helper()
	return &SamplingBridge{
		Manager: nil,
		Limiter: NewSamplingLimiter(limit, time.Minute),
		complete: func(taskName string, req *llm.ChatRequest) (*llm.ChatResponse, config.ModelInfo, error) {
			if captured != nil {
				*captured = append(*captured, req)
			}
			return &llm.ChatResponse{Content: "ok"}, config.ModelInfo{Name: "test-model"}, nil
		},
	}
}

// newSamplingRequest 造一条最小可用的采样请求。
func newSamplingRequest(maxTokens int) *SamplingRequest {
	return &SamplingRequest{
		Messages:  []json.RawMessage{json.RawMessage(`{"role":"user","content":"hello"}`)},
		MaxTokens: maxTokens,
	}
}

// TestSamplingMaxTokensIsClamped 验证服务端给的 token 上限被夹住。
func TestSamplingMaxTokensIsClamped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var captured []*llm.ChatRequest
	bridge := newSamplingBridgeForTest(t, DefaultSamplingRequestsPerMinute, &captured)

	// 超大值 → 夹到上限。
	_, err := bridge.HandleSamplingRequest(ctx, newSamplingRequest(999999))
	require.NoError(t, err)
	require.Len(t, captured, 1)
	require.NotNil(t, captured[0].MaxTokens)
	assert.Equal(t, DefaultSamplingMaxTokens, *captured[0].MaxTokens, "超限的 maxTokens 必须夹到上限")

	// 正常值 → 原样透传。
	_, err = bridge.HandleSamplingRequest(ctx, newSamplingRequest(512))
	require.NoError(t, err)
	require.Len(t, captured, 2)
	require.NotNil(t, captured[1].MaxTokens)
	assert.Equal(t, 512, *captured[1].MaxTokens, "正常范围内的 maxTokens 必须原样透传")

	// 服务端没给（<=0）→ 用默认值（等于上限）。
	_, err = bridge.HandleSamplingRequest(ctx, newSamplingRequest(0))
	require.NoError(t, err)
	require.Len(t, captured, 3)
	require.NotNil(t, captured[2].MaxTokens)
	assert.Equal(t, DefaultSamplingMaxTokens, *captured[2].MaxTokens, "未指定时应使用默认上限")
}

// TestSamplingRateLimitRejectsExcessRequests 验证超出配额的采样请求被拒绝。
func TestSamplingRateLimitRejectsExcessRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const quota = 3
	var captured []*llm.ChatRequest
	bridge := newSamplingBridgeForTest(t, quota, &captured)

	// 窗口内允许的次数不受影响。
	for i := 0; i < quota; i++ {
		_, err := bridge.HandleSamplingRequest(ctx, newSamplingRequest(256))
		require.NoError(t, err, "窗口内的第 %d 次请求应当放行", i+1)
	}
	require.Len(t, captured, quota)

	// 超出的那次被拒，且错误信息要指明是限流。
	_, err := bridge.HandleSamplingRequest(ctx, newSamplingRequest(256))
	require.Error(t, err, "超出配额的请求必须被拒绝")
	assert.Contains(t, err.Error(), "限流", "错误信息必须指明是限流")
	assert.Len(t, captured, quota, "被拒的请求不应触达宿主模型")
}
