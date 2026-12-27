// 插件包上传暂存与 zip 解压安全性的单元测试（zip slip 防护）。
package runtime

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// writeTestZip 在指定目录生成一个测试 zip 包；dirs 为目录条目。
func writeTestZip(t *testing.T, dir string, files map[string]string, dirs []string) string {
	t.Helper()
	path := filepath.Join(dir, "plugin.zip")
	f, err := os.Create(path)
	require.NoError(t, err)
	zw := zip.NewWriter(f)
	for _, d := range dirs {
		_, err := zw.Create(d)
		require.NoError(t, err)
	}
	for name, content := range files {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())
	return path
}

// TestExtractPluginZipValid 验证正常 zip 包可解压出文件与目录。
func TestExtractPluginZipValid(t *testing.T) {
	dir := t.TempDir()
	zipPath := writeTestZip(t, dir, map[string]string{
		"plugin.py":        "print('hi')",
		"sub/dir/data.txt": "data",
	}, []string{"empty/"})

	dest := filepath.Join(dir, "dest")
	require.NoError(t, os.MkdirAll(dest, 0o755))

	count, err := ExtractPluginZip(zipPath, dest)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	content, err := os.ReadFile(filepath.Join(dest, "plugin.py"))
	require.NoError(t, err)
	require.Equal(t, "print('hi')", string(content))

	_, err = os.Stat(filepath.Join(dest, "sub", "dir", "data.txt"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dest, "empty"))
	require.NoError(t, err)
}

// TestExtractPluginZipRejectsTraversal 验证 zip slip 防护：拒绝 "../"、
// 绝对路径与 Windows 盘符路径，并且不会在目标目录之外落盘。
func TestExtractPluginZipRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "dest")
	require.NoError(t, os.MkdirAll(dest, 0o755))

	// 相对路径穿越。
	zipPath := writeTestZip(t, dir, map[string]string{"../evil.txt": "evil"}, nil)
	_, err := ExtractPluginZip(zipPath, dest)
	require.Error(t, err)
	require.Contains(t, err.Error(), "非法路径")
	_, statErr := os.Stat(filepath.Join(dir, "evil.txt"))
	require.True(t, os.IsNotExist(statErr), "穿越文件不能写到目标目录之外")

	// 绝对路径。
	zipPath = writeTestZip(t, t.TempDir(), map[string]string{"/abs.txt": "evil"}, nil)
	_, err = ExtractPluginZip(zipPath, dest)
	require.Error(t, err)
	require.Contains(t, err.Error(), "非法路径")

	// Windows 盘符路径。
	zipPath = writeTestZip(t, t.TempDir(), map[string]string{"C:/evil.txt": "evil"}, nil)
	_, err = ExtractPluginZip(zipPath, dest)
	require.Error(t, err)

	// 中间夹带穿越片段。
	zipPath = writeTestZip(t, t.TempDir(), map[string]string{"a/../../evil.txt": "evil"}, nil)
	_, err = ExtractPluginZip(zipPath, dest)
	require.Error(t, err)
}

// TestUploadStoreStageAndClaim 验证上传暂存、领取与凭证单次性。
func TestUploadStoreStageAndClaim(t *testing.T) {
	store, err := NewUploadStore(t.TempDir())
	require.NoError(t, err)
	owner := "github.example.demo"
	data := []byte("上传内容")
	token, err := store.Stage(owner, data)
	require.NoError(t, err)
	require.NotEmpty(t, token)

	// 领取后文件落到插件数据目录，内容与摘要一致。
	projectRoot := t.TempDir()
	info, err := store.Claim(owner, token, projectRoot)
	require.NoError(t, err)
	path, _ := info["path"].(string)
	require.NotEmpty(t, path)
	require.Contains(t, path, owner)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, content)
	sum := sha256.Sum256(data)
	require.Equal(t, hex.EncodeToString(sum[:]), info["sha256"])

	// 同一凭证不能重复领取。
	_, err = store.Claim(owner, token, projectRoot)
	require.Error(t, err)

	// 非法 owner（路径片段）/ 空内容 / 超过 20 MiB。
	_, err = store.Stage("bad/id", data)
	require.Error(t, err)
	_, err = store.Stage(owner, nil)
	require.Error(t, err)
	_, err = store.Stage(owner, make([]byte, MaxUploadBytes+1))
	require.Error(t, err)
}

// TestUploadStoreCapacityLimit 验证单插件未领取数量上限。
func TestUploadStoreCapacityLimit(t *testing.T) {
	store, err := NewUploadStore(t.TempDir())
	require.NoError(t, err)
	owner := "github.example.demo"
	for i := 0; i < MaxPendingPerPlugin; i++ {
		_, err := store.Stage(owner, []byte("x"))
		require.NoError(t, err)
	}

	// 第 9 个文件触发容量错误（调用方应返回 429）。
	_, err = store.Stage(owner, []byte("x"))
	var capacity *UploadCapacityError
	require.True(t, errors.As(err, &capacity))
}

// TestUploadStoreCleanupExpired 验证过期暂存文件会被回收。
func TestUploadStoreCleanupExpired(t *testing.T) {
	root := t.TempDir()
	store, err := NewUploadStore(root)
	require.NoError(t, err)
	owner := "github.example.demo"
	token, err := store.Stage(owner, []byte("x"))
	require.NoError(t, err)

	// 手动把记录改为已过期，Cleanup 后文件应被删除。
	store.mu.Lock()
	for i := range store.records {
		store.records[i].Expires = time.Now().Add(-time.Minute)
	}
	store.mu.Unlock()
	store.Cleanup()

	_, statErr := os.Stat(filepath.Join(root, token))
	require.True(t, os.IsNotExist(statErr))
	require.Empty(t, store.records)
}
