// 本文件覆盖沙盒写入的两道额外护栏：
//
//   - TestWriteToProtectedPathIsRejected：受保护路径（凭据 / 系统关键文件）不许写；
//   - TestSpillFileIsCreatedExclusivelyWithTightPermissions：spill 临时文件独占创建 + 0600。
//
// 两条护栏与「先读再写」**互相独立**：拒绝理由各不相同，互不覆盖。
package computer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriteToProtectedPathIsRejected 验证受保护路径检查：
//
//   - 内置清单确实覆盖 ~/.ssh/authorized_keys 这类凭据文件；
//   - 命中清单的路径 ⇒ 写入被拒，理由是「受保护路径」；
//   - 普通工作目录文件 ⇒ 仍然允许写；
//   - 与「先读再写」的拒绝理由**不是同一条**（两条护栏独立生效）。
func TestWriteToProtectedPathIsRejected(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, writeTool := newFileTools(t, service)

	// ① 内置清单：家目录下的 SSH 授权文件属于受保护路径（只做判定，不碰真实文件）。
	home, err := os.UserHomeDir()
	require.NoError(t, err, "应能取到用户家目录")
	authorizedKeys := filepath.Join(home, ".ssh", "authorized_keys")
	err = service.checkProtectedPath(authorizedKeys)
	require.Error(t, err, "%s 应属于受保护路径", authorizedKeys)
	assert.Contains(t, err.Error(), "受保护路径", "错误信息应说明是受保护路径")

	// ② 命中清单的路径 ⇒ 写入被拒。
	// 这里用一条指向工作目录内的自定义条目：既能走完整的工具路径，
	// 又不用往用户真实的 ~/.ssh 里写测试文件。
	service.ProtectedPaths = []string{filepath.Join(service.Workspace(), "secrets")}
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    filepath.Join("secrets", "id_rsa"),
		"content": "-----BEGIN PRIVATE KEY-----",
	})
	require.Error(t, err, "受保护路径不应被写入")
	assert.Contains(t, err.Error(), "受保护路径", "错误信息应说明是受保护路径")

	// ③ 普通工作目录文件 ⇒ 仍然允许写。
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "notes.txt",
		"content": "hello",
	})
	require.NoError(t, err, "普通工作目录文件应允许写")

	// ④ 与「先读再写」的理由必须是两条不同的（互不覆盖）。
	unread := filepath.Join(service.Workspace(), "unread.txt")
	require.NoError(t, os.WriteFile(unread, []byte("x"), 0o644))
	_, baselineErr := writeTool.Execute(context.Background(), map[string]any{
		"path":    "unread.txt",
		"content": "y",
	})
	require.Error(t, baselineErr, "没读过的已有文件应被拒")
	assert.Contains(t, baselineErr.Error(), "未读取过", "错误信息应说明是没读过")
	assert.NotContains(t, baselineErr.Error(), "受保护路径", "与受保护路径的理由应不同")

	// 读过一次再写 ⇒ 允许（证明上面的拒绝不是因为别的原因）。
	_, err = readTool.Execute(context.Background(), map[string]any{"path": "unread.txt"})
	require.NoError(t, err)
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "unread.txt",
		"content": "z",
	})
	require.NoError(t, err, "读过的文件应允许写")
}

// TestSpillFileIsCreatedExclusivelyWithTightPermissions 验证 spill 临时文件：
//
//   - 独占创建（O_EXCL）⇒ 并发创建同名文件只有一个成功，另一个失败（不会互相覆盖）；
//   - 权限 0600 ⇒ 只有本人可读写（POSIX 上校验；Windows 不实现 POSIX 权限位）。
func TestSpillFileIsCreatedExclusivelyWithTightPermissions(t *testing.T) {
	dir := t.TempDir()

	// ① 并发两次创建同名 spill 文件：只有一个成功。
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			handle, err := createSpillFile(dir, "concurrent.txt")
			if err == nil {
				_ = handle.Close()
			}
			results <- err
		}()
	}
	wg.Wait()
	close(results)

	okCount, failCount := 0, 0
	for err := range results {
		if err == nil {
			okCount++
		} else {
			failCount++
		}
	}
	assert.Equal(t, 1, okCount, "并发创建同名 spill 文件应只有一个成功")
	assert.Equal(t, 1, failCount, "另一个应因独占创建失败（不能互相覆盖）")

	// ② 权限只有本人可读写（Windows 不实现 POSIX 权限位，跳过校验）。
	spillPath := filepath.Join(dir, "private.txt")
	handle, err := createSpillFile(dir, "private.txt")
	require.NoError(t, err)
	require.NoError(t, handle.Close())
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(spillPath)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "spill 文件应只有本人可读写")
	}

	// ③ 沙盒状态不再使用可预测的 "<目标>.tmp" 临时名（改为随机后缀的 spill 文件）。
	service := newHardeningServiceWithTimeout(t, 30)
	require.NoError(t, service.Stop(context.Background()))
	require.NoError(t, service.Start(context.Background()))
	predictable := filepath.Join(service.Root(), "runtime.json.tmp")
	_, statErr := os.Stat(predictable)
	assert.True(t, os.IsNotExist(statErr), "不应再留下可预测的 runtime.json.tmp")
}
