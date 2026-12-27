package market

// 插件市场“安装包校验”的回归测试。
//
//  1. manifest 不合法的插件包（缺 name / version，或 version 不是严格三段式）
//     必须在落盘前被拒绝，并给出指明具体字段的错误；安装目录里不得留下
//     任何插件目录或暂存目录。
//  2. 包内文件路径试图逃出安装目录（../../evil、绝对路径等）时，必须被拒绝
//     或被约束在安装根目录内 —— 安装根目录之外不得出现任何文件。
//
// 这两条都是“第三方插件包进入本机文件系统”的第一道闸门。

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newMarketInstallService 起一个带本地信息源的市场服务：index 指向本地 zip。
// 返回服务实例与安装根目录。
func newMarketInstallService(t *testing.T, zipData []byte) (*Service, string) {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pkg.zip":
			_, _ = w.Write(zipData)
		case "/index.json":
			_, _ = w.Write(mustIndexJSON(t, testIndexEntry(
				"tester.demo", "Demo 插件", "1.0.0", server.URL+"/pkg.zip", "",
			)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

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
	return service, root
}

// marketManifestJSON 把自定义 manifest 序列化成 JSON。
func marketManifestJSON(t *testing.T, manifest map[string]any) []byte {
	t.Helper()
	data, err := json.MarshalIndent(manifest, "", "  ")
	require.NoError(t, err)
	return data
}

// assertNothingInstalled 断言安装目录里没有插件目录，也没有暂存目录。
func assertNothingInstalled(t *testing.T, service *Service) {
	t.Helper()
	entries, err := os.ReadDir(service.pluginsDir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotEqual(t, "tester_demo", entry.Name(), "安装失败不得留下插件目录")
		assert.False(t, strings.HasPrefix(entry.Name(), ".market-install-"),
			"安装失败不得留下暂存目录")
	}
	installed, err := service.InstalledPlugins()
	require.NoError(t, err)
	assert.Empty(t, installed, "安装失败后不得有已安装插件")
}

// findFilesNamed 在目录树里查找同名文件，返回相对路径列表。
func findFilesNamed(t *testing.T, root, name string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == name {
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			out = append(out, rel)
		}
		return nil
	})
	require.NoError(t, err)
	return out
}

// TestMarketInstallValidatesThePackage 验证非法 manifest 的插件包被拒绝且不落盘。
func TestMarketInstallValidatesThePackage(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(manifest map[string]any)
		wantErr string
	}{
		{
			name:    "缺少 name",
			mutate:  func(m map[string]any) { delete(m, "name") },
			wantErr: "name 不能为空",
		},
		{
			name:    "缺少 version",
			mutate:  func(m map[string]any) { delete(m, "version") },
			wantErr: "version 必须为严格三段式版本号",
		},
		{
			name:    "version 不是三段式",
			mutate:  func(m map[string]any) { m["version"] = "1.0" },
			wantErr: "version 必须为严格三段式版本号",
		},
		{
			name:    "version 带 v 前缀",
			mutate:  func(m map[string]any) { m["version"] = "v1.0.0" },
			wantErr: "version 必须为严格三段式版本号",
		},
		{
			name:    "缺少 id",
			mutate:  func(m map[string]any) { delete(m, "id") },
			wantErr: "id 不能为空",
		},
		{
			name:    "缺少 license",
			mutate:  func(m map[string]any) { delete(m, "license") },
			wantErr: "license 不能为空",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := testManifest("tester.demo", "Demo 插件", "1.0.0")
			tc.mutate(manifest)
			zipData := buildZip(t, map[string][]byte{
				"demo/_manifest.json": marketManifestJSON(t, manifest),
				"demo/plugin.py":      []byte("print('hello')\n"),
			})

			service, root := newMarketInstallService(t, zipData)
			ctx := context.Background()
			result, err := service.Install(ctx, "tester.demo", "latest")
			require.Error(t, err, "非法 manifest 必须被拒绝")
			require.Nil(t, result)
			require.Contains(t, err.Error(), tc.wantErr, "错误信息应当指明具体问题")

			// 安装目录与安装根目录都不得留下插件。
			assertNothingInstalled(t, service)
			require.NoDirExists(t, filepath.Join(root, "data", "plugins", "tester_demo"))
		})
	}
}

// TestMarketInstallDoesNotEscapeItsRoot 验证包内越界路径不会写到安装目录之外。
func TestMarketInstallDoesNotEscapeItsRoot(t *testing.T) {
	cases := []struct {
		name    string
		entry   string
		wantErr string
	}{
		{name: "相对越界路径", entry: "../../evil.txt", wantErr: "非法路径"},
		{name: "嵌套越界路径", entry: "demo/../../evil.txt", wantErr: "非法路径"},
		{name: "绝对路径", entry: "/evil.txt", wantErr: "非法路径"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := testManifest("tester.demo", "Demo 插件", "1.0.0")
			zipData := buildZip(t, map[string][]byte{
				"demo/_manifest.json": marketManifestJSON(t, manifest),
				"demo/plugin.py":      []byte("print('hello')\n"),
				tc.entry:              []byte("pwned\n"),
			})

			service, root := newMarketInstallService(t, zipData)
			ctx := context.Background()
			result, err := service.Install(ctx, "tester.demo", "latest")
			require.Error(t, err, "含越界路径的插件包必须被拒绝")
			require.Nil(t, result)
			require.Contains(t, err.Error(), tc.wantErr)

			// 越界文件不得出现在安装根目录里的任何位置。
			found := findFilesNamed(t, root, "evil.txt")
			require.Empty(t, found, "越界文件不得被写到安装根目录内: %v", found)
			require.NoFileExists(t, filepath.Join(root, "data", "evil.txt"))
			require.NoFileExists(t, filepath.Join(root, "evil.txt"))

			// 也没有发布出插件目录。
			assertNothingInstalled(t, service)
		})
	}
}
