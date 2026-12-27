// 本文件覆盖目录列举与文件搜索的边界（实现见 tools.go 的 listDirTool 与 search.go）：
//
//   - TestListDirStaysInsideWorkspaceAndDoesNotFollowSymlinks：列目录不越界、不跟随符号链接；
//   - TestSearchFilesIsBoundedAndStaysInsideWorkspace：搜索结果有界、越界路径被拒。
//
// 两条护栏的共同底线：**沙盒只看得到工作目录里的东西** ✓ ——
// 目录里放一个指向外部的链接，也读不到外部的内容 ✓✓。
package computer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
)

// listToolOf 取出 list_dir 工具。
func listToolOf(t *testing.T, service *Service) contracts.Tool {
	t.Helper()
	registry := newFakeRegistry()
	require.NoError(t, service.RegisterTools(registry))
	tool, ok := registry.Get("list_dir")
	require.True(t, ok, "应注册 list_dir")
	return tool
}

// searchToolOf 取出 search_files 工具。
func searchToolOf(t *testing.T, service *Service) contracts.Tool {
	t.Helper()
	registry := newFakeRegistry()
	require.NoError(t, service.RegisterTools(registry))
	tool, ok := registry.Get("search_files")
	require.True(t, ok, "应注册 search_files")
	return tool
}

// makeEscapeLink 在工作目录内造一个指向外部目录的链接。
//
// 优先用符号链接；Windows 没有符号链接权限时退回目录联接 ✓。
func makeEscapeLink(t *testing.T, workspace, outsideDir string) {
	t.Helper()
	link := filepath.Join(workspace, "escape_link")
	err := os.Symlink(outsideDir, link)
	if err == nil {
		return
	}
	if runtime.GOOS != "windows" {
		t.Skipf("当前系统不允许创建符号链接，跳过该用例: %v", err)
	}
	cmd := exec.Command("cmd", "/c", "mklink", "/J", link, outsideDir)
	output, mkErr := cmd.CombinedOutput()
	require.NoError(t, mkErr, "创建目录联接失败: %s", string(output))
}

// TestListDirStaysInsideWorkspaceAndDoesNotFollowSymlinks 验证列目录的三条边界：
//
//   - 工作目录内的目录能正常列出 ✓；
//   - 目录里指向外部的符号链接**不被跟随** ✓（外部内容不出现 ✓）；
//   - 列工作目录外的路径 ⇒ **拒绝** ✓。
func TestListDirStaysInsideWorkspaceAndDoesNotFollowSymlinks(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	listTool := listToolOf(t, service)

	// ① 工作目录内的普通文件应列出来 ✓。
	notesDir := filepath.Join(service.Workspace(), "notes")
	require.NoError(t, os.MkdirAll(notesDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(notesDir, "inside.txt"), []byte("hello"), 0o644))

	// 准备一个工作目录外的目录，并在工作目录里放一个指向它的链接 ✓。
	outsideDir := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o644))
	makeEscapeLink(t, notesDir, outsideDir)
	raw, err := listTool.Execute(context.Background(), map[string]any{"path": "notes"})
	require.NoError(t, err, "列工作目录内的目录应成功")
	payload, ok := raw.(map[string]any)
	require.True(t, ok)
	items, ok := payload["items"].([]map[string]any)
	require.True(t, ok)
	require.Equal(t, 2, payload["total_count"], "应统计目录里的条目数")

	names := make(map[string]map[string]any, len(items))
	for _, item := range items {
		names[item["name"].(string)] = item
	}
	require.Contains(t, names, "inside.txt", "工作目录内的文件应列出来")
	// 链接目标里的内容**不应出现** ✓（不跟随符号链接 ✓）。
	assert.NotContains(t, names, "secret.txt", "不应列出链接目标里的内容")
	// 链接本身会被列出来（只标出来，不跟随 ✓）。
	linkItem, ok := names["escape_link"]
	require.True(t, ok, "链接本身应出现在列表里")
	assert.Equal(t, true, linkItem["is_link"], "链接应被标记出来（符号链接或目录联接）")

	// ③ 列工作目录外的路径 ⇒ 拒绝 ✓。
	_, err = listTool.Execute(context.Background(), map[string]any{"path": "../"})
	require.Error(t, err, "列工作目录外的路径必须被拒绝")
	assert.Contains(t, err.Error(), "越界")
}

// TestSearchFilesIsBoundedAndStaysInsideWorkspace 验证搜索的三条边界：
//
//   - 匹配很多时**返回条数有上限** ✓，并**明确说明已截断** ✓；
//   - 搜工作目录外 ⇒ **拒绝** ✓；
//   - 搜不到符号链接指向的外部内容 ✓（不跟随符号链接 ✓）。
func TestSearchFilesIsBoundedAndStaysInsideWorkspace(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	_, writeTool := newFileTools(t, service)
	searchTool := searchToolOf(t, service)

	// ① 造 30 个文件、每个 10 处匹配 ⇒ 共 300 处匹配 ✓。
	for index := 0; index < 30; index++ {
		content := ""
		for line := 0; line < 10; line++ {
			content += "needle line\n"
		}
		_, err := writeTool.Execute(context.Background(), map[string]any{
			"path":    filepath.Join("bulk", "file"+string(rune('a'+index%26))+string(rune('0'+index/26))+".txt"),
			"content": content,
		})
		require.NoError(t, err)
	}

	raw, err := searchTool.Execute(context.Background(), map[string]any{
		"pattern": "needle",
		"target":  "content",
		"limit":   5,
	})
	require.NoError(t, err)
	payload, ok := raw.(map[string]any)
	require.True(t, ok)
	matches, ok := payload["matches"].([]map[string]any)
	require.True(t, ok)
	assert.Len(t, matches, 5, "返回条数应受 limit 限制")
	assert.Equal(t, true, payload["truncated"], "应明确说明结果已截断")
	reason, _ := payload["limit_reason"].(string)
	assert.Contains(t, reason, "截断", "应说明截断原因")
	assert.Equal(t, true, payload["total_count_is_lower_bound"], "截断时总命中数只能当下界")

	// ② 搜工作目录外 ⇒ 拒绝 ✓。
	_, err = searchTool.Execute(context.Background(), map[string]any{
		"pattern": "needle",
		"target":  "content",
		"path":    "../",
	})
	require.Error(t, err, "搜工作目录外必须被拒绝")
	assert.Contains(t, err.Error(), "越界")

	// ③ 符号链接指向外部的文件不应被搜到 ✓。
	outsideDir := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "leaked.txt"), []byte("needle outside\n"), 0o644))
	makeEscapeLink(t, service.Workspace(), outsideDir)

	raw, err = searchTool.Execute(context.Background(), map[string]any{
		"pattern": "outside",
		"target":  "content",
	})
	require.NoError(t, err)
	payload, ok = raw.(map[string]any)
	require.True(t, ok)
	matches, ok = payload["matches"].([]map[string]any)
	if ok {
		for _, match := range matches {
			assert.NotContains(t, match["path"], "leaked.txt", "不应搜到链接目标里的内容")
		}
	}
	assert.Equal(t, 0, payload["total_count"], "不应搜到工作目录外的内容")

	// ④ 按名字搜时，链接也**不应**被当成普通文件列出来 ✓
	// （Hermes 的 find -type f 同样排除链接 ✓）——
	// 这条断言是这道护栏的**可观测点** ✓：去掉护栏它就会红 ✓✓。
	raw, err = searchTool.Execute(context.Background(), map[string]any{
		"pattern": "*",
		"target":  "files",
	})
	require.NoError(t, err)
	payload, ok = raw.(map[string]any)
	require.True(t, ok)
	if names, ok := payload["files"].([]string); ok {
		for _, name := range names {
			assert.NotContains(t, name, "escape_link", "链接不应被当成普通文件列出")
		}
	}
}
