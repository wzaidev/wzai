// 本文件覆盖沙盒的「先读再写」保护（实现见 baseline.go）：
//
//   - TestWriteToUnreadExistingFileIsRejected：没读过的**已有文件**不许覆盖；
//   - TestWriteAfterExternalModificationIsRejected：读完之后文件被外部改过 → 基线漂移 → 拒绝。
//
// 新建文件始终允许；读过的文件允许写（内容没变的话）；
// 本沙盒自己写过的文件也允许继续写。
package computer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
)

// newFileTools 启动沙盒并取出 read_file / write_file 工具。
func newFileTools(t *testing.T, service *Service) (contracts.Tool, contracts.Tool) {
	t.Helper()
	registry := newFakeRegistry()
	require.NoError(t, service.RegisterTools(registry))
	readTool, ok := registry.Get("read_file")
	require.True(t, ok, "应注册 read_file")
	writeTool, ok := registry.Get("write_file")
	require.True(t, ok, "应注册 write_file")
	return readTool, writeTool
}

// TestWriteToUnreadExistingFileIsRejected 验证「先读再写」的三种情形：
//
//   - 已存在但**没读过**的文件 → 拒绝，且原内容一字不动；
//   - **新文件** → 允许；
//   - **读过**的文件 → 允许（读会登记内容指纹基线）。
func TestWriteToUnreadExistingFileIsRejected(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, writeTool := newFileTools(t, service)

	// ① 已存在但没读过的文件 → 拒绝。
	existing := filepath.Join(service.Workspace(), "existing.txt")
	require.NoError(t, os.WriteFile(existing, []byte("original"), 0o644))
	_, err := writeTool.Execute(context.Background(), map[string]any{
		"path":    "existing.txt",
		"content": "overwritten",
	})
	require.Error(t, err, "没读过的已有文件不应被覆盖")
	assert.Contains(t, err.Error(), "未读取过", "错误信息应说明原因")
	data, readErr := os.ReadFile(existing)
	require.NoError(t, readErr)
	assert.Equal(t, "original", string(data), "被拒绝时不应修改原文件")

	// ② 新文件 → 允许。
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "fresh.txt",
		"content": "new content",
	})
	require.NoError(t, err, "新建文件应始终允许")
	data, err = os.ReadFile(filepath.Join(service.Workspace(), "fresh.txt"))
	require.NoError(t, err)
	assert.Equal(t, "new content", string(data))

	// ③ 读过一次再写 → 允许（读登记了基线）。
	_, err = readTool.Execute(context.Background(), map[string]any{"path": "fresh.txt"})
	require.NoError(t, err)
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "fresh.txt",
		"content": "updated content",
	})
	require.NoError(t, err, "读过的文件应允许写")
	data, err = os.ReadFile(filepath.Join(service.Workspace(), "fresh.txt"))
	require.NoError(t, err)
	assert.Equal(t, "updated content", string(data))
}

// TestWriteAfterExternalModificationIsRejected 验证基线漂移会被发现：
// 读一次 → 文件被**外部**改掉 → 再写 → 拒绝，且外部的改动不被覆盖。
func TestWriteAfterExternalModificationIsRejected(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, writeTool := newFileTools(t, service)

	// 先写一个新文件（写成功同样会登记基线）。
	_, err := writeTool.Execute(context.Background(), map[string]any{
		"path":    "drift.txt",
		"content": "v1",
	})
	require.NoError(t, err)

	// 读一次 → 登记基线（内容指纹 + mtime + 大小）。
	_, err = readTool.Execute(context.Background(), map[string]any{"path": "drift.txt"})
	require.NoError(t, err)

	// 外部把文件改掉（模拟别人或别的进程改了）。
	target := filepath.Join(service.Workspace(), "drift.txt")
	require.NoError(t, os.WriteFile(target, []byte("v2-external"), 0o644))

	// 再写 → 基线漂移 → 拒绝。
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "drift.txt",
		"content": "v3-agent",
	})
	require.Error(t, err, "读之后被改过的文件不应被写入")
	assert.Contains(t, err.Error(), "修改过", "错误信息应说明是基线漂移")

	// 外部的内容没被动过。
	data, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	assert.Equal(t, "v2-external", string(data), "被拒绝时不应覆盖外部改动")
}
