// Package market 文档读取的单元测试。
package market

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDocumentLocalReadme 验证已安装插件的本地 README 读取与截断。
func TestDocumentLocalReadme(t *testing.T) {
	root := t.TempDir()
	// 禁用默认信息源，避免测试触网。
	disabled := false
	service := New(root, Options{Sources: &Sources{
		Sources: []Source{{ID: "official", Kind: "github", Enabled: &disabled}},
	}})
	ctx := context.Background()

	pluginDir := filepath.Join(root, "data", "plugins", "demo")
	require.NoError(t, os.MkdirAll(pluginDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(pluginDir, "_manifest.json"),
		testManifestJSON(t, "tester.demo", "Demo 插件", "1.0.0"), 0o644))
	readme := strings.Repeat("文档内容", 200)
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "README.md"), []byte(readme), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "CHANGELOG.md"), []byte("# 更新\n- 修复问题"), 0o644))

	result, err := service.Readme(ctx, "tester.demo", 500)
	require.NoError(t, err)
	require.True(t, result.Success)
	require.Equal(t, "tester.demo", result.PluginID)
	require.Equal(t, "local", result.SourceType)
	require.Equal(t, 800, result.Chars)
	require.True(t, result.Truncated)
	require.Equal(t, 500, len([]rune(result.Content)))

	// 本地更新日志同样优先返回。
	changelog, err := service.Changelog(ctx, "tester.demo", 800)
	require.NoError(t, err)
	require.Contains(t, changelog.Content, "修复问题")
	require.Equal(t, "local", changelog.SourceType)
}

// TestDocumentInlineChangelog 验证 manifest 内联 changelog 直接返回。
func TestDocumentInlineChangelog(t *testing.T) {
	dir := t.TempDir()
	manifest := testManifest("tester.demo", "Demo", "1.0.0")
	manifest["changelog"] = "# 更新\n- 修复问题"
	content, ok, err := readLocalDocument(dir, manifest, DocumentChangelog)
	require.NoError(t, err)
	require.True(t, ok)
	require.Contains(t, content, "修复问题")
}

// TestReadLocalDocumentRejectsEscape 验证声明路径逃逸插件目录时被拒绝。
func TestReadLocalDocumentRejectsEscape(t *testing.T) {
	dir := t.TempDir()
	manifest := testManifest("tester.demo", "Demo", "1.0.0")
	manifest["changelog"] = "../outside.md"
	_, _, err := readLocalDocument(dir, manifest, DocumentChangelog)
	require.Error(t, err)
}

// TestDocumentTruncationRunes 验证按字符（而非字节）截断，避免截断多字节字符。
func TestDocumentTruncationRunes(t *testing.T) {
	result := buildDocumentResult("tester.demo", "Demo", DocumentReadme, "中文中文中文", "src", "remote", 500)
	require.False(t, result.Truncated)
	require.Equal(t, 6, result.Chars)

	small := buildDocumentResult("tester.demo", "Demo", DocumentReadme, strings.Repeat("中", 600), "src", "remote", 500)
	require.True(t, small.Truncated)
	require.Equal(t, 500, len([]rune(small.Content)))
}

// TestGitHubRawURL 验证仓库地址到 raw 地址的转换。
func TestGitHubRawURL(t *testing.T) {
	resolved, err := githubRawURL("https://github.com/tester/demo.git", "main", "README.md")
	require.NoError(t, err)
	require.Equal(t, "https://raw.githubusercontent.com/tester/demo/main/README.md", resolved)

	_, err = githubRawURL("https://example.com/tester/demo", "main", "README.md")
	require.Error(t, err)
}
