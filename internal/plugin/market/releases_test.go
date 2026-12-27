// Package market 发布下载、zip 元信息、安装 / 卸载 / 更新检查的单元测试。
package market

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestDownloadReleaseSHA256 验证下载大小限制与 sha256 强校验。
func TestDownloadReleaseSHA256(t *testing.T) {
	payload := []byte("fake-plugin-zip-content")
	sum := sha256.Sum256(payload)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	// 摘要匹配：下载成功。
	dest := filepath.Join(t.TempDir(), "pkg.zip")
	info, err := DownloadRelease(context.Background(), server.Client(), Release{
		DownloadURL: server.URL,
		SHA256:      hex.EncodeToString(sum[:]),
	}, dest, 1<<20)
	require.NoError(t, err)
	require.Equal(t, int64(len(payload)), info.Size)
	require.Equal(t, hex.EncodeToString(sum[:]), info.SHA256)
	content, err := os.ReadFile(dest)
	require.NoError(t, err)
	require.Equal(t, payload, content)

	// 摘要不匹配：拒绝并删除临时文件。
	dest2 := filepath.Join(t.TempDir(), "bad.zip")
	_, err = DownloadRelease(context.Background(), server.Client(), Release{
		DownloadURL: server.URL,
		SHA256:      "0000000000000000000000000000000000000000000000000000000000000000",
	}, dest2, 1<<20)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sha256")
	_, statErr := os.Stat(dest2)
	require.True(t, os.IsNotExist(statErr))

	// 超过大小上限：拒绝。
	dest3 := filepath.Join(t.TempDir(), "big.zip")
	_, err = DownloadRelease(context.Background(), server.Client(), Release{DownloadURL: server.URL}, dest3, 4)
	require.Error(t, err)
	require.Contains(t, err.Error(), "上限")
}

// TestResolveRelease 验证 latest / 指定 tag / 撤回 / 预发布版本解析。
func TestResolveRelease(t *testing.T) {
	entry := CatalogEntry{
		ID: "tester.demo", Name: "Demo", Version: "1.1.0",
		Repo: "https://github.com/tester/demo",
		Releases: []Release{
			{Version: "1.0.0", Tag: "v1.0.0", DownloadURL: "https://example.com/1.0.0.zip"},
			{Version: "1.1.0", Tag: "v1.1.0", Prerelease: true},
			{Version: "0.9.0", Tag: "v0.9.0", Yanked: true},
		},
	}

	latest, err := ResolveRelease(entry, "latest")
	require.NoError(t, err)
	require.Equal(t, "1.0.0", latest.Version, "latest 应跳过预发布版本")

	specific, err := ResolveRelease(entry, "v1.1.0")
	require.NoError(t, err)
	require.Equal(t, "1.1.0", specific.Version)

	_, err = ResolveRelease(entry, "0.9.0")
	require.Error(t, err)
	require.Contains(t, err.Error(), "撤回")

	_, err = ResolveRelease(entry, "2.0.0")
	require.Error(t, err)
	require.Contains(t, err.Error(), "不存在")

	// 没有发布列表时使用条目自身的版本与下载地址。
	fallback, err := ResolveRelease(CatalogEntry{
		ID: "tester.demo", Version: "2.0.0", Release: "v2.0.0",
		Repo: "https://github.com/tester/demo",
	}, "latest")
	require.NoError(t, err)
	require.Equal(t, "2.0.0", fallback.Version)
	require.Equal(t, "https://github.com/tester/demo/archive/refs/tags/v2.0.0.zip", fallback.DownloadURL)
}

// TestInspectZip 验证只读取 zip 中的 manifest，不执行安装。
func TestInspectZip(t *testing.T) {
	dir := t.TempDir()
	zipPath := writeZipFile(t, dir, buildPluginZip(t, "tester.demo", "Demo 插件", "1.2.0"))

	inspection, err := InspectZip(zipPath, "1.0.0", "1.0.0")
	require.NoError(t, err)
	require.Equal(t, "tester.demo", inspection.Manifest.ID)
	require.Equal(t, "Demo 插件", inspection.Manifest.Name)
	require.Equal(t, "1.2.0", inspection.Manifest.Version)
	require.Equal(t, "demo", inspection.Root)
	require.Equal(t, 2, inspection.Entries)
	require.Greater(t, inspection.TotalBytes, int64(0))

	// 缺少 manifest 的 zip 被拒绝。
	badPath := writeZipFile(t, t.TempDir(), buildZip(t, map[string][]byte{
		"README.md": []byte("# demo"),
	}))
	_, err = InspectZip(badPath, "1.0.0", "1.0.0")
	require.Error(t, err)
	require.Contains(t, err.Error(), "_manifest.json")
}

// TestInstallUninstallAndUpdate 验证安装 / 卸载往返与更新检测。
func TestInstallUninstallAndUpdate(t *testing.T) {
	zipData := buildPluginZip(t, "tester.demo", "Demo 插件", "1.0.0")
	sum := sha256.Sum256(zipData)

	var indexBody atomic.Value
	var server *httptest.Server
	var mu sync.Mutex
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pkg.zip":
			_, _ = w.Write(zipData)
		case "/index.json":
			body, _ := indexBody.Load().([]byte)
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setVersion := func(version string) {
		mu.Lock()
		defer mu.Unlock()
		indexBody.Store(mustIndexJSON(t, testIndexEntry(
			"tester.demo", "Demo 插件", version, server.URL+"/pkg.zip", hex.EncodeToString(sum[:]),
		)))
	}
	setVersion("1.0.0")

	sources := &Sources{
		Version: 1,
		Sources: []Source{{
			ID:       "test",
			Kind:     "json",
			IndexURL: server.URL + "/index.json",
			Enabled:  boolPtr(true),
		}},
	}
	root := t.TempDir()
	service := New(root, Options{
		Sources:          sources,
		HTTPClient:       server.Client(),
		RequestTimeout:   2 * time.Second,
		CatalogTTL:       time.Minute,
		MaxDownloadBytes: 1 << 20,
		HostVersion:      "1.0.0",
		SDKVersion:       "1.0.0",
	})
	ctx := context.Background()
	require.NoError(t, service.Start(ctx))
	defer func() { require.NoError(t, service.Stop(ctx)) }()

	// 安装最新版本。
	result, err := service.Install(ctx, "tester.demo", "latest")
	require.NoError(t, err)
	require.Equal(t, "tester.demo", result.PluginID)
	require.Equal(t, "1.0.0", result.Version)
	require.Equal(t, 1, result.Installs)
	require.DirExists(t, result.Path)
	require.FileExists(t, filepath.Join(result.Path, "_manifest.json"))
	require.FileExists(t, filepath.Join(result.Path, "plugin.py"))

	// 重复安装返回冲突。
	_, err = service.Install(ctx, "tester.demo", "latest")
	require.Error(t, err)
	marketErr, ok := IsMarketError(err)
	require.True(t, ok)
	require.Equal(t, 409, marketErr.StatusCode)

	installed, err := service.InstalledPlugins()
	require.NoError(t, err)
	require.Len(t, installed, 1)
	require.Equal(t, "tester.demo", installed[0].ID)

	// 搜索与详情返回本地安装统计。
	search, err := service.Search(ctx, "demo", 1, 10)
	require.NoError(t, err)
	require.Len(t, search.Items, 1)
	require.Equal(t, 1, search.Items[0].Stats.Installs)
	detail, err := service.Get(ctx, "tester.demo")
	require.NoError(t, err)
	require.Equal(t, "tester.demo", detail.ID)
	require.Equal(t, 1, detail.Stats.Installs)

	// 反馈写入后计入统计。
	feedback, err := service.Feedback(ctx, "tester.demo", 5, "很好用")
	require.NoError(t, err)
	require.Equal(t, "tester.demo", feedback.PluginID)
	require.Equal(t, 5, *feedback.Rating)

	// 版本相同：没有更新。
	updates, err := service.CheckUpdates(ctx)
	require.NoError(t, err)
	require.Len(t, updates, 1)
	require.False(t, updates[0].UpdateAvailable)

	// 索引升级后强制刷新，检测到更新。
	setVersion("1.1.0")
	require.NoError(t, service.Refresh(ctx))
	updates, err = service.CheckUpdates(ctx)
	require.NoError(t, err)
	require.Len(t, updates, 1)
	require.True(t, updates[0].UpdateAvailable)
	require.Equal(t, "1.0.0", updates[0].InstalledVersion)
	require.Equal(t, "1.1.0", updates[0].LatestVersion)

	// 统计包含安装次数与插件数量。
	stats, err := service.Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Plugins)
	require.Equal(t, 1, stats.Installed)
	require.Equal(t, 1, stats.Installs)
	require.Equal(t, 1, stats.Feedback)
	require.Equal(t, 1, stats.InstallsByPlugin["tester.demo"])

	// 卸载后目录被删除。
	uninstalled, err := service.Uninstall(ctx, "tester.demo")
	require.NoError(t, err)
	require.Equal(t, "tester.demo", uninstalled.PluginID)
	_, statErr := os.Stat(result.Path)
	require.True(t, os.IsNotExist(statErr))
	installed, err = service.InstalledPlugins()
	require.NoError(t, err)
	require.Empty(t, installed)

	// 再次卸载返回 404。
	_, err = service.Uninstall(ctx, "tester.demo")
	require.Error(t, err)
	marketErr, ok = IsMarketError(err)
	require.True(t, ok)
	require.Equal(t, 404, marketErr.StatusCode)
}

// TestInstallRejectsSHA256Mismatch 验证安装链路在摘要不匹配时拒绝落盘。
func TestInstallRejectsSHA256Mismatch(t *testing.T) {
	zipData := buildPluginZip(t, "tester.demo", "Demo 插件", "1.0.0")
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pkg.zip":
			_, _ = w.Write(zipData)
		case "/index.json":
			_, _ = w.Write(mustIndexJSON(t, testIndexEntry(
				"tester.demo", "Demo 插件", "1.0.0", server.URL+"/pkg.zip",
				"1111111111111111111111111111111111111111111111111111111111111111",
			)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	root := t.TempDir()
	service := New(root, Options{
		Sources: &Sources{Sources: []Source{{
			ID: "test", Kind: "json", IndexURL: server.URL + "/index.json", Enabled: boolPtr(true),
		}}},
		HTTPClient:     server.Client(),
		RequestTimeout: 2 * time.Second,
		HostVersion:    "1.0.0",
		SDKVersion:     "1.0.0",
	})
	ctx := context.Background()
	_, err := service.Install(ctx, "tester.demo", "latest")
	require.Error(t, err)
	require.Contains(t, err.Error(), "sha256")
	installed, err := service.InstalledPlugins()
	require.NoError(t, err)
	require.Empty(t, installed)
}

// boolPtr 返回布尔指针。
func boolPtr(v bool) *bool { return &v }
