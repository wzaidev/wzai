// Package market 信息源配置的单元测试。
package market

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDefaultSources 验证默认信息源指向官方 plugin-repo 索引。
func TestDefaultSources(t *testing.T) {
	sources := DefaultSources()
	require.Equal(t, "official", sources.Active)
	require.Len(t, sources.EnabledSources(), 1)

	source := sources.EnabledSources()[0]
	indexURL, err := sources.IndexURLFor(source)
	require.NoError(t, err)
	require.Equal(t, "https://raw.githubusercontent.com/Mai-with-u/plugin-repo/main/plugin_details.json", indexURL)
	require.Equal(t,
		"https://raw.githubusercontent.com/Mai-with-u/plugin-repo/main/plugin_versions.json",
		sources.ReleasesURLFor(source))
}

// TestSourcesLoadSaveRoundTrip 验证设置文件读写与缺失时的默认值。
func TestSourcesLoadSaveRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "market", "sources.json")

	// 文件不存在时返回默认配置。
	loaded, err := LoadSources(path)
	require.NoError(t, err)
	require.Len(t, loaded.Sources, 1)

	// 保存后重新读取。
	enabled := false
	loaded.Sources = append(loaded.Sources, Source{
		ID:       "custom",
		Name:     "自定义索引",
		Kind:     "json",
		IndexURL: "https://example.com/index.json",
		Priority: 10,
		Enabled:  &enabled,
	})
	require.NoError(t, loaded.Save(path))

	reloaded, err := LoadSources(path)
	require.NoError(t, err)
	require.Len(t, reloaded.Sources, 2)
	// 禁用的信息源不参与合并。
	require.Len(t, reloaded.EnabledSources(), 1)

	// 格式错误直接报错。
	require.NoError(t, os.WriteFile(path, []byte("{not-json"), 0o644))
	_, err = LoadSources(path)
	require.Error(t, err)

	// 缺少 id 的配置直接报错。
	require.NoError(t, os.WriteFile(path, []byte(`{"sources":[{"kind":"json","index_url":"https://example.com"}]}`), 0o644))
	_, err = LoadSources(path)
	require.Error(t, err)
}

// TestSourcesIndexURLFromRepository 验证从 GitHub 仓库推导 raw 索引地址。
func TestSourcesIndexURLFromRepository(t *testing.T) {
	sources := &Sources{}
	indexURL, err := sources.IndexURLFor(Source{
		ID:         "github",
		Kind:       "github",
		Repository: "https://github.com/Mai-with-u/plugin-repo.git",
		Branch:     "dev",
		IndexFile:  "index.json",
	})
	require.NoError(t, err)
	require.Equal(t, "https://raw.githubusercontent.com/Mai-with-u/plugin-repo/dev/index.json", indexURL)

	// 非法仓库地址。
	_, err = sources.IndexURLFor(Source{ID: "bad", Kind: "github", Repository: "not-a-repo"})
	require.Error(t, err)
}
