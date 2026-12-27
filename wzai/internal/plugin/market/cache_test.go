// Package market 目录缓存的单元测试：TTL、条件请求与原子持久化。
package market

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestCacheConditionalRequestNotModified 验证 ETag 条件请求命中 304 时不重新下载正文。
func TestCacheConditionalRequestNotModified(t *testing.T) {
	const body = `{"plugins":[]}`
	var requests, downloads int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		downloads++
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Last-Modified", "Wed, 01 Jan 2025 00:00:00 GMT")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	cacheDir := t.TempDir()
	cache, err := NewCache(cacheDir, 8)
	require.NoError(t, err)
	key := "index:" + server.URL
	loader := NewHTTPLoader(server.Client(), server.URL, 2*time.Second, 1<<20)

	// 首次请求：缓存未命中，下载正文并保存 ETag。
	first, err := cache.Get(context.Background(), key, time.Hour, false, loader)
	require.NoError(t, err)
	require.False(t, first.Hit)
	require.Equal(t, body, string(first.Body))
	require.Equal(t, 1, requests)
	require.Equal(t, 1, downloads)

	// TTL 内再次读取：直接命中，不再发起请求。
	second, err := cache.Get(context.Background(), key, time.Hour, false, loader)
	require.NoError(t, err)
	require.True(t, second.Hit)
	require.Equal(t, body, string(second.Body))
	require.Equal(t, 1, requests)

	// TTL 过期：带 If-None-Match 发起条件请求，服务端返回 304。
	third, err := cache.Get(context.Background(), key, 0, false, loader)
	require.NoError(t, err)
	require.False(t, third.Hit)
	require.True(t, third.NotModified)
	require.Equal(t, body, string(third.Body))
	require.Equal(t, 2, requests)
	require.Equal(t, 1, downloads, "304 不应重新下载正文")

	// 重新打开缓存目录：磁盘缓存仍可命中。
	reopened, err := NewCache(cacheDir, 8)
	require.NoError(t, err)
	fourth, err := reopened.Get(context.Background(), key, time.Hour, false, loader)
	require.NoError(t, err)
	require.True(t, fourth.Hit)
	require.Equal(t, body, string(fourth.Body))
	require.Equal(t, 2, requests)
}

// TestCacheInvalidate 验证按前缀失效内存与磁盘缓存。
func TestCacheInvalidate(t *testing.T) {
	cache, err := NewCache(t.TempDir(), 8)
	require.NoError(t, err)
	key := "index:https://example.com/plugins.json"
	loader := func(ctx context.Context, prior Validators) (LoaderResult, error) {
		return LoaderResult{Body: []byte(`[]`), ETag: `"v1"`}, nil
	}
	_, err = cache.Get(context.Background(), key, time.Hour, false, loader)
	require.NoError(t, err)
	require.Equal(t, 1, cache.Len())

	cache.Invalidate("index:")
	require.Equal(t, 0, cache.Len())

	// 失效后必须重新加载。
	result, err := cache.Get(context.Background(), key, time.Hour, false, loader)
	require.NoError(t, err)
	require.False(t, result.Hit)
}

// TestCacheConcurrentSharedRequest 验证并发读取合并为一次加载。
func TestCacheConcurrentSharedRequest(t *testing.T) {
	cache, err := NewCache(t.TempDir(), 8)
	require.NoError(t, err)
	key := "index:shared"

	started := make(chan struct{})
	release := make(chan struct{})
	calls := 0
	loader := func(ctx context.Context, prior Validators) (LoaderResult, error) {
		calls++
		close(started)
		<-release
		return LoaderResult{Body: []byte(`{"ok":true}`)}, nil
	}

	results := make(chan CacheResult, 2)
	go func() {
		result, _ := cache.Get(context.Background(), key, time.Hour, false, loader)
		results <- result
	}()
	<-started
	go func() {
		result, _ := cache.Get(context.Background(), key, time.Hour, false, loader)
		results <- result
	}()
	// 等待第二个请求进入等待队列后再放行加载。
	time.Sleep(20 * time.Millisecond)
	close(release)

	first := <-results
	second := <-results
	require.Equal(t, 1, calls, "并发请求应合并为一次加载")
	require.Equal(t, `{"ok":true}`, string(first.Body))
	require.Equal(t, `{"ok":true}`, string(second.Body))
}
