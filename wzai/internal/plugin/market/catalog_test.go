// Package market 清单合并、搜索与分页的单元测试。
package market

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParseIndexManifestPreferred 验证索引条目优先使用 manifest 中的 ID / 版本。
func TestParseIndexManifestPreferred(t *testing.T) {
	raw := map[string]any{
		"id":       "market.demo",
		"version":  "0.9.0",
		"manifest": testManifest("tester.demo", "Demo 插件", "1.2.0"),
	}
	entries, err := ParseIndex(mustIndexJSON(t, raw))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "tester.demo", entries[0].ID)
	require.Equal(t, "Demo 插件", entries[0].Name)
	require.Equal(t, "1.2.0", entries[0].Version)
	require.Equal(t, "https://github.com/tester/demo", entries[0].Repo)
	require.Equal(t, []string{"command"}, entries[0].Permissions)

	// 也支持 {"plugins": [...]} 布局。
	wrapped := []byte(`{"plugins": [` + string(mustIndexJSON(t, raw))[1:len(mustIndexJSON(t, raw))-1] + `]}`)
	entries, err = ParseIndex(wrapped)
	require.NoError(t, err)
	require.Len(t, entries, 1)

	// manifest_version 过低的条目被跳过。
	old := map[string]any{
		"id":       "old.demo",
		"name":     "Old",
		"version":  "1.0.0",
		"manifest": map[string]any{"manifest_version": 1, "id": "old.demo", "name": "Old", "version": "1.0.0"},
	}
	entries, err = ParseIndex(mustIndexJSON(t, old))
	require.NoError(t, err)
	require.Empty(t, entries)
}

// TestMergeCatalogsDedupeHighestVersion 验证按插件 ID 去重并保留最高 semver。
func TestMergeCatalogsDedupeHighestVersion(t *testing.T) {
	low := CatalogEntry{
		ID: "tester.demo", Name: "Demo", Version: "1.9.9",
		Sources: []string{"official"}, Tags: []string{"工具"},
	}
	high := CatalogEntry{
		ID: "TESTER.DEMO", Name: "Demo", Version: "1.10.0",
		Sources: []string{"cnb"}, Tags: []string{"网络"},
		DownloadURL: "https://example.com/demo.zip",
	}
	other := CatalogEntry{ID: "tester.other", Name: "Alpha", Version: "0.1.0"}

	merged := MergeCatalogs([]CatalogEntry{low, other}, []CatalogEntry{high})
	require.Len(t, merged, 2)

	byID := map[string]CatalogEntry{}
	for _, entry := range merged {
		byID[entry.ID] = entry
	}
	demo, ok := byID["TESTER.DEMO"]
	require.True(t, ok)
	// semver 比较必须按数值：1.10.0 > 1.9.9。
	require.Equal(t, "1.10.0", demo.Version)
	require.Equal(t, "https://example.com/demo.zip", demo.DownloadURL)
	require.ElementsMatch(t, []string{"official", "cnb"}, demo.Sources)
	require.ElementsMatch(t, []string{"工具", "网络"}, demo.Tags)

	// 结果按名称排序。
	require.Equal(t, "Alpha", merged[0].Name)
}

// TestMergeCatalogsPrefersDownloadURLOnTie 验证版本相同时优先保留带下载地址的条目。
func TestMergeCatalogsPrefersDownloadURLOnTie(t *testing.T) {
	a := CatalogEntry{ID: "tester.demo", Name: "Demo", Version: "1.0.0"}
	b := CatalogEntry{ID: "tester.demo", Name: "Demo", Version: "1.0.0", DownloadURL: "https://example.com/a.zip"}
	merged := MergeCatalogs([]CatalogEntry{a}, []CatalogEntry{b})
	require.Len(t, merged, 1)
	require.Equal(t, "https://example.com/a.zip", merged[0].DownloadURL)
}

// TestSearchCatalogFilterAndPagination 验证关键词筛选、排序与分页。
func TestSearchCatalogFilterAndPagination(t *testing.T) {
	entries := []CatalogEntry{
		{ID: "a.one", Name: "Alpha", Version: "1.0.0", Description: "demo tool", Tags: []string{"工具"}, Downloads: 10, UpdatedAt: "2024-01-01"},
		{ID: "a.two", Name: "Beta", Version: "1.0.0", Description: "demo helper", Tags: []string{"工具", "网络"}, Downloads: 30, UpdatedAt: "2024-03-01"},
		{ID: "a.three", Name: "Gamma", Version: "1.0.0", Description: "other", Tags: []string{"网络"}, Downloads: 20, UpdatedAt: "2024-02-01"},
		{ID: "a.four", Name: "Delta", Version: "1.0.0", Description: "demo extra", Tags: []string{"工具"}, Downloads: 40, UpdatedAt: "2024-04-01"},
		{ID: "a.five", Name: "Epsilon", Version: "1.0.0", Description: "demo last", Tags: []string{"工具"}, Downloads: 0, UpdatedAt: "2024-05-01"},
	}

	result, err := SearchCatalog(entries, "demo", 2, 2, SortByName)
	require.NoError(t, err)
	require.Equal(t, 5, result.Total)
	require.Equal(t, 4, result.Matched)
	require.Equal(t, 2, result.TotalPages)
	require.False(t, result.HasNext)
	require.True(t, result.HasPrevious)
	require.Len(t, result.Items, 2)
	// 按名称排序后第二页是 Delta / Epsilon。
	require.Equal(t, "Delta", result.Items[0].Name)
	require.Equal(t, "Epsilon", result.Items[1].Name)
	require.Equal(t, []string{"工具", "网络"}, result.Categories)

	// 按下载量排序时缺失指标（0）不参与排序。
	sorted, err := SearchCatalog(entries, "", 1, 10, SortByDownloads)
	require.NoError(t, err)
	require.Len(t, sorted.Items, 4)
	require.Equal(t, 40, sorted.Items[0].Downloads)
	require.Equal(t, 10, sorted.Items[3].Downloads)

	// 按更新时间倒序。
	sorted, err = SearchCatalog(entries, "", 1, 10, SortByUpdated)
	require.NoError(t, err)
	require.Equal(t, "a.five", sorted.Items[0].ID)

	// 参数校验。
	_, err = SearchCatalog(entries, "", 0, 10, SortByName)
	require.Error(t, err)
	_, err = SearchCatalog(entries, "", 1, 51, SortByName)
	require.Error(t, err)
	_, err = SearchCatalog(entries, "", 1, 10, "likes")
	require.Error(t, err)

	// 超出范围的页码返回空列表而不是错误。
	result, err = SearchCatalog(entries, "", 99, 2, SortByName)
	require.NoError(t, err)
	require.Empty(t, result.Items)
	require.False(t, result.HasNext)
}

// TestFilterByCategory 验证分类筛选。
func TestFilterByCategory(t *testing.T) {
	entries := []CatalogEntry{
		{ID: "a.one", Name: "Alpha", Tags: []string{"工具"}},
		{ID: "a.two", Name: "Beta", Tags: []string{"网络"}},
	}
	require.Len(t, FilterByCategory(entries, "工具"), 1)
	require.Len(t, FilterByCategory(entries, ""), 2)
	require.Empty(t, FilterByCategory(entries, "不存在"))
}
