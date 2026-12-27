package news

// 资讯服务的单元测试（news.go）。
//
// 覆盖：解析规则（缺 items / 空标题会被丢弃）、缓存 TTL、
// 以及**回源失败时保留上一份可用数据**的降级行为。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseItems 验证解析规则。
func TestParseItems(t *testing.T) {
	payload := []byte(`{
		"items": [
			{"id":"1","title":"第一条","summary":"摘要","url":"http://x/1","source":"s","published_at":"2026-11-12","pinned":true},
			{"id":"2","title":"   ","summary":"空标题应被丢弃"},
			{"id":"3","title":"第三条"}
		],
		"total": 3,
		"updated_at": "2026-11-12T00:00:00Z"
	}`)
	resp, err := ParseItems(payload)
	require.NoError(t, err)
	require.Len(t, resp.Items, 2, "空标题的条目应被丢弃")
	assert.Equal(t, "第一条", resp.Items[0].Title)
	assert.True(t, resp.Items[0].Pinned)
	assert.Equal(t, "第三条", resp.Items[1].Title)
	assert.Equal(t, 3, resp.Total)
	assert.Equal(t, "2026-11-12T00:00:00Z", resp.UpdatedAt)
}

// TestParseItemsMissingItems 验证缺少 items 列表时报错。
func TestParseItemsMissingItems(t *testing.T) {
	_, err := ParseItems([]byte(`{"total":0}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "items")
}

// TestParseItemsInvalidJSON 验证非法 JSON 报错。
func TestParseItemsInvalidJSON(t *testing.T) {
	_, err := ParseItems([]byte(`{not json`))
	require.Error(t, err)
}

// TestFetchCachesResponse 验证第二次请求命中缓存、不再打远程。
func TestFetchCachesResponse(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"id":"1","title":"缓存测试"}],"total":1}`))
	}))
	defer srv.Close()

	svc := NewService(srv.URL)
	ctx := context.Background()

	first, err := svc.Fetch(ctx, false)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)

	second, err := svc.Fetch(ctx, false)
	require.NoError(t, err)
	assert.Equal(t, first.Items[0].Title, second.Items[0].Title)
	assert.Equal(t, int32(1), atomic.LoadInt32(&hits), "缓存有效期内不应重复回源")
}

// TestFetchForceBypassesCache 验证 force 会绕过缓存。
func TestFetchForceBypassesCache(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"items":[{"id":"1","title":"强制刷新"}],"total":1}`))
	}))
	defer srv.Close()

	svc := NewService(srv.URL)
	ctx := context.Background()
	_, err := svc.Fetch(ctx, false)
	require.NoError(t, err)
	_, err = svc.Fetch(ctx, true)
	require.NoError(t, err)
	assert.Equal(t, int32(2), atomic.LoadInt32(&hits), "force 应强制回源")
}

// TestFetchFallsBackToStaleCache 验证回源失败时保留上一份可用数据。
func TestFetchFallsBackToStaleCache(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"1","title":"旧数据"}],"total":1}`))
	}))
	defer srv.Close()

	svc := NewService(srv.URL)
	ctx := context.Background()

	good, err := svc.Fetch(ctx, false)
	require.NoError(t, err)

	// 让缓存过期并让回源失败。
	fail.Store(true)
	svc.cacheTTL = 0

	stale, err := svc.Fetch(ctx, false)
	require.NoError(t, err, "回源失败但有可用缓存时不应报错")
	require.Len(t, stale.Items, 1)
	assert.Equal(t, good.Items[0].Title, stale.Items[0].Title, "应返回上一份可用数据")
}

// TestFetchNoCacheAndRemoteFails 验证既无缓存又回源失败时返回错误。
func TestFetchNoCacheAndRemoteFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	svc := NewService(srv.URL)
	_, err := svc.Fetch(context.Background(), false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP")
}

// TestFetchConcurrent 验证并发拉取不会把服务打崩（缓存写入有锁保护）。
func TestFetchConcurrent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Millisecond)
		_, _ = w.Write([]byte(`{"items":[{"id":"1","title":"并发"}],"total":1}`))
	}))
	defer srv.Close()

	svc := NewService(srv.URL)
	ctx := context.Background()
	done := make(chan struct{}, 8)
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			resp, err := svc.Fetch(ctx, false)
			assert.NoError(t, err)
			if resp != nil {
				assert.NotEmpty(t, resp.Items)
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}
