// Package market 的测试辅助函数。
package market

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// testManifest 构造一个可通过 runtime.ParseManifest 校验的 manifest v2。
func testManifest(id, name, version string) map[string]any {
	return map[string]any{
		"manifest_version": 2,
		"version":          version,
		"name":             name,
		"description":      "测试插件",
		"author": map[string]any{
			"name": "Tester",
			"url":  "https://example.com/tester",
		},
		"license": "MIT",
		"urls": map[string]any{
			"repository": "https://github.com/tester/demo",
		},
		"host_application": map[string]any{
			"min_version": "0.0.1",
			"max_version": "99.99.99",
		},
		"sdk": map[string]any{
			"min_version": "0.0.1",
			"max_version": "99.99.99",
		},
		"capabilities": []string{"command"},
		"i18n": map[string]any{
			"default_locale": "zh-CN",
		},
		"id": id,
	}
}

// testManifestJSON 返回格式化后的 manifest JSON。
func testManifestJSON(t *testing.T, id, name, version string) []byte {
	t.Helper()
	data, err := json.MarshalIndent(testManifest(id, name, version), "", "  ")
	require.NoError(t, err)
	return data
}

// buildZip 在内存中生成 zip 包。
func buildZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, content := range files {
		entry, err := writer.Create(name)
		require.NoError(t, err)
		_, err = entry.Write(content)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return buffer.Bytes()
}

// buildPluginZip 生成带一层插件目录的插件包。
func buildPluginZip(t *testing.T, id, name, version string) []byte {
	t.Helper()
	return buildZip(t, map[string][]byte{
		"demo/_manifest.json": testManifestJSON(t, id, name, version),
		"demo/plugin.py":      []byte("print('hello')\n"),
	})
}

// writeZipFile 把 zip 内容写入临时文件。
func writeZipFile(t *testing.T, dir string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, "plugin.zip")
	require.NoError(t, os.WriteFile(path, data, 0o644))
	return path
}

// testIndexEntry 构造官方 plugin-repo 风格的索引条目。
func testIndexEntry(id, name, version, downloadURL, sha256 string) map[string]any {
	return map[string]any{
		"id":           id,
		"name":         name,
		"description":  name + " 的描述",
		"version":      version,
		"repo":         "https://github.com/tester/demo",
		"release":      "v" + version,
		"download_url": downloadURL,
		"sha256":       sha256,
		"tags":         []string{"工具"},
		"permissions":  []string{"send_message"},
	}
}

// mustIndexJSON 把索引条目序列化为 JSON 数组。
func mustIndexJSON(t *testing.T, entries ...map[string]any) []byte {
	t.Helper()
	data, err := json.MarshalIndent(entries, "", "  ")
	require.NoError(t, err)
	return data
}
