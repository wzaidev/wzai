package llm

// 本文件钉住「调用上下文真的传导到 HTTP 层」这件事。
//
// 背景：`ChatRequest.ReqCtx` 的契约写的是「硬超时/取消从此传导到 HTTP 层」，
// 但 Gemini 与 Responses 两个客户端用的是 `http.NewRequest`（**不带 ctx**）⇒
// 运行期的取消与硬超时**根本到不了在途的 HTTP 请求**：
// 用户按了停止，模型还在烧钱；调度器的 hard_timeout 对这两家提供方也不生效。
// OpenAI 客户端本来就是对的（`http.NewRequestWithContext`），所以差距只在两家。
//
// 本文件断言的是**我们真正能控制的那件事**：
// 「ctx 一取消，客户端**立刻**返回，而不是一直等到 http.Client 的超时」。
// ⚠️ 不断言「服务端看到连接断开」——
// 实测（Go 1.26 + Windows）：**带请求体**时，取消 ctx 后服务端 handler
// 可能要等到自己的读超时才会发现连接没了（Go 传输层的行为，不是我们的代码）。
// 那是**服务端**能不能及时察觉的事，我们管不了；
// 我们能管、也必须保证的是「**客户端不再等**」✓ ——
// 否则运行期会被一个已经取消的请求拖住（回合停不下来、调度器排不出去）。
//
// 所以断言方式是：**取消之后，客户端必须在远早于客户端超时（5s）的时间内返回** ✓。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// slowServer 起一个「收到请求后一直不回应」的测试服务（模拟慢速提供方）。
func slowServer(t *testing.T) (url string, arrived <-chan struct{}) {
	t.Helper()
	arrivedCh := make(chan struct{}, 1)
	// release 保证测试结束时 handler 一定能退出，
	// 否则 srv.Close() 会等一个仍在阻塞的请求，把测试**挂到超时** ✗。
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrivedCh <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return srv.URL, arrivedCh
}

// assertCancelReturnsPromptly 断言「取消 ⇒ 客户端立刻返回 ErrCanceled」。
//
// timeout 是客户端自身的 http.Client 超时（本文件用 baseProvider 的 5 秒）；
// 断言的返回上限取它的**一半** ⇒
// 「没接 ctx」的旧实现会一直等到客户端超时 ⇒ 必然超时失败 ✓。
func assertCancelReturnsPromptly(t *testing.T, cancel context.CancelFunc, arrived <-chan struct{}, done <-chan error, clientTimeout time.Duration) {
	t.Helper()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("请求没有抵达服务端")
	}

	cancel()

	limit := clientTimeout / 2
	start := time.Now()
	select {
	case err := <-done:
		elapsed := time.Since(start)
		assert.Error(t, err, "被取消的调用应当返回错误")
		var llmErr *Error
		if assert.ErrorAs(t, err, &llmErr) {
			assert.Equal(t, ErrCanceled, llmErr.Kind,
				"取消必须被识别为「已取消」，不能混成网络故障（网络故障可重试，取消不可重试）")
		}
		assert.Less(t, elapsed, limit,
			"取消之后必须在客户端超时之前返回（否则运行期会被一个已取消的请求拖住）")
	case <-time.After(limit):
		t.Fatalf("取消 ctx 之后客户端没有在 %s 内返回 —— ctx 没有传到 HTTP 层", limit)
	}
}

// TestGeminiRequestIsCancelledWithContext 验证 Gemini 客户端把 ctx 接到 HTTP 请求上。
func TestGeminiRequestIsCancelledWithContext(t *testing.T) {
	url, arrived := slowServer(t)
	provider := baseProvider("gemini", url)
	client := NewGeminiClient(provider)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.Chat(&ChatRequest{Model: "m", ReqCtx: ctx, Messages: []ContentMessage{UserText("hi")}})
		done <- err
	}()

	assertCancelReturnsPromptly(t, cancel, arrived, done, time.Duration(provider.Timeout)*time.Second)
}

// TestResponsesRequestIsCancelledWithContext 验证 Responses 客户端把 ctx 接到 HTTP 请求上。
func TestResponsesRequestIsCancelledWithContext(t *testing.T) {
	url, arrived := slowServer(t)
	provider := baseProvider("responses", url)
	client := NewResponsesClient(provider)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.Chat(&ChatRequest{Model: "m", ReqCtx: ctx, Messages: []ContentMessage{UserText("hi")}})
		done <- err
	}()

	assertCancelReturnsPromptly(t, cancel, arrived, done, time.Duration(provider.Timeout)*time.Second)
}
