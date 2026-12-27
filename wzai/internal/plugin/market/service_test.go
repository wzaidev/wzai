// Package market 服务入口的单元测试：Stats 与 Get。
package market

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestServiceSearchAndStats 验证通过服务读取多源索引、统计与分页。
func TestServiceSearchAndStats(t *testing.T) {
	var indexBody atomic.Value
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.json" {
			body, _ := indexBody.Load().([]byte)
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	indexBody.Store(mustIndexJSON(t,
		testIndexEntry("tester.demo", "Demo 插件", "1.0.0", "https://example.com/a.zip", ""),
		testIndexEntry("tester.tool", "工具集", "2.0.0", "https://example.com/b.zip", ""),
	))
	// 让两个条目的分类不同，便于按分类断言。
	// （testIndexEntry 默认都带“工具”标签。）

	root := t.TempDir()
	service := New(root, Options{
		Sources: &Sources{Sources: []Source{{
			ID: "test", Kind: "json", IndexURL: server.URL + "/index.json", Enabled: boolPtr(true),
		}}},
		HTTPClient:     server.Client(),
		RequestTimeout: 2 * time.Second,
		CatalogTTL:     time.Minute,
		HostVersion:    "1.0.0",
		SDKVersion:     "1.0.0",
	})
	ctx := context.Background()
	require.NoError(t, service.Start(ctx))
	defer func() { require.NoError(t, service.Stop(ctx)) }()

	search, err := service.Search(ctx, "Demo 插件", 1, 10)
	require.NoError(t, err)
	require.Equal(t, 2, search.Total)
	require.Len(t, search.Items, 1)
	require.Equal(t, "Demo 插件", search.Items[0].Name)
	require.Equal(t, 0, search.Items[0].Stats.Installs)

	// 名称精确匹配的工具集单独命中。
	search, err = service.Search(ctx, "工具集", 1, 10)
	require.NoError(t, err)
	require.Len(t, search.Items, 1)
	require.Equal(t, "tester.tool", search.Items[0].ID)

	detail, err := service.Get(ctx, "tester.demo")
	require.NoError(t, err)
	require.Equal(t, "tester.demo", detail.ID)
	require.Equal(t, "https://github.com/tester/demo", detail.Repo)
	require.Equal(t, []string{"工具"}, detail.Tags)
	require.ElementsMatch(t, []string{"工具"}, search.Categories)

	// 模糊匹配多个插件时返回 409。
	_, err = service.Get(ctx, "tester")
	require.Error(t, err)
	marketErr, ok := IsMarketError(err)
	require.True(t, ok)
	require.Equal(t, 409, marketErr.StatusCode)

	// 没有任何匹配返回 404。
	_, err = service.Get(ctx, "完全不存在的插件")
	require.Error(t, err)
	marketErr, ok = IsMarketError(err)
	require.True(t, ok)
	require.Equal(t, 404, marketErr.StatusCode)

	stats, err := service.Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, stats.Plugins)
	require.Equal(t, 0, stats.Installed)
	require.Equal(t, 0, stats.Installs)
	require.Len(t, stats.InstallsByPlugin, 2)
	require.Equal(t, 2, stats.Categories["工具"])
}

// TestServiceRefreshInvalidatesCache 验证 Refresh 后强制重新读取索引。
func TestServiceRefreshInvalidatesCache(t *testing.T) {
	var indexBody atomic.Value
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.json" {
			body, _ := indexBody.Load().([]byte)
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	indexBody.Store(mustIndexJSON(t, testIndexEntry("tester.demo", "Demo", "1.0.0", "", "")))
	root := t.TempDir()
	service := New(root, Options{
		Sources: &Sources{Sources: []Source{{
			ID: "test", Kind: "json", IndexURL: server.URL + "/index.json", Enabled: boolPtr(true),
		}}},
		HTTPClient:     server.Client(),
		RequestTimeout: 2 * time.Second,
		CatalogTTL:     time.Hour,
	})
	ctx := context.Background()
	require.NoError(t, service.Start(ctx))
	defer func() { require.NoError(t, service.Stop(ctx)) }()

	detail, err := service.Get(ctx, "tester.demo")
	require.NoError(t, err)
	require.Equal(t, "1.0.0", detail.Version)

	// 更新索引版本后强制刷新，读取到新版本。
	indexBody.Store(mustIndexJSON(t, testIndexEntry("tester.demo", "Demo", "1.1.0", "", "")))
	require.NoError(t, service.Refresh(ctx))
	detail, err = service.Get(ctx, "tester.demo")
	require.NoError(t, err)
	require.Equal(t, "1.1.0", detail.Version)
}
