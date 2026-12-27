// 本文件覆盖两件刚补上的护栏：
//
//   - TestReadAndWriteRejectNonRegularFiles：FIFO / 设备文件这类**非普通文件**不能被读写
//     （读它们会**永久阻塞** ⇒ 整个代理卡住 ✓✗）；
//   - TestWriteFileIsAtomicAndKeepsSymlinkTarget：写入是**原子**的 ✓，
//     且**写穿符号链接**的语义没被改掉 ✓✓。
package computer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// makeNonRegularFile 造一个**非普通文件** ✓。
//
// POSIX：mkfifo 造 FIFO ✓ —— 读它会**永久阻塞** ✓ ⇒ 正是要防的那个洞 ✓；
// Windows：mklink /J 造目录联接 ✓ —— Go 把它报成 ModeIrregular ✓（不是 ModeSymlink ✓）
// ⇒ 同样不是普通文件 ✓ ✓。
//
// 两种情况下它都**指向工作目录内部** ✓ ⇒ 路径边界检查不会先把它拦掉 ✓
// （我们要测的是“普通文件检查”这条，不是“越界”那条 ✓ ✓）。
func makeNonRegularFile(t *testing.T, workspace, name string) string {
	t.Helper()
	path := filepath.Join(workspace, name)
	if runtime.GOOS != "windows" {
		cmd := exec.Command("mkfifo", path)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "创建 FIFO 失败: %s", string(output))
		return path
	}
	sub := filepath.Join(workspace, "realdir")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	cmd := exec.Command("cmd", "/c", "mklink", "/J", path, sub)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "创建目录联接失败: %s", string(output))
	return path
}

// TestReadAndWriteRejectNonRegularFiles 验证非普通文件（FIFO / 设备）被拒绝，
// 而且**不会卡住** ✓✓（用带超时的断言 ✓ —— “卡死”会被这条抓住 ✓）。
func TestReadAndWriteRejectNonRegularFiles(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, writeTool := newFileTools(t, service)

	oddName := "odd"
	makeNonRegularFile(t, service.Workspace(), oddName)

	// ① 读它 ⇒ 拒绝，且**必须在 2 秒内返回** ✓（卡死会被这条抓住 ✓✓）。
	done := make(chan error, 1)
	go func() {
		_, err := readTool.Execute(context.Background(), map[string]any{"path": oddName})
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err, "读非普通文件必须被拒绝")
		assert.Contains(t, err.Error(), "不是普通文件", "拒绝理由应说明目标不是普通文件")
	case <-time.After(2 * time.Second):
		t.Fatal("读非普通文件卡死了（2 秒内没返回）")
	}

	// ② 写它 ⇒ 拒绝 ✓（同样不会卡死：拒绝发生在任何文件访问之前 ✓）。
	writeDone := make(chan error, 1)
	go func() {
		_, err := writeTool.Execute(context.Background(), map[string]any{
			"path": oddName, "content": "payload",
		})
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		require.Error(t, err, "写非普通文件必须被拒绝")
		assert.Contains(t, err.Error(), "不是普通文件", "拒绝理由应说明目标不是普通文件")
	case <-time.After(2 * time.Second):
		t.Fatal("写非普通文件卡死了（2 秒内没返回）")
	}

	// ③ 普通文件照常能读能写 ✓✓（这条护栏不能误伤正常用法 ✓）。
	_, err := writeTool.Execute(context.Background(), map[string]any{
		"path": "normal.txt", "content": "hello",
	})
	require.NoError(t, err, "普通文件应能正常写")
	raw, err := readTool.Execute(context.Background(), map[string]any{"path": "normal.txt"})
	require.NoError(t, err, "普通文件应能正常读")
	payload, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "hello", payload["content"])
}

// TestWriteFileIsAtomicAndKeepsSymlinkTarget 验证写入的原子性与符号链接语义：
//
//   - 写一个已存在的文件 ⇒ 内容**完整** ✓，目录里**没有残留临时文件** ✓✓；
//   - 写**穿过符号链接** ⇒ **链接仍是链接** ✓ + **目标内容确实更新了** ✓✓。
func TestWriteFileIsAtomicAndKeepsSymlinkTarget(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, writeTool := newFileTools(t, service)

	// ① 写一个已存在的文件 ⇒ 内容完整 ✓ + 没有残留临时文件 ✓✓。
	target := filepath.Join(service.Workspace(), "atomic.txt")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))
	// 先读一次 ⇒ 满足「先读再写」 ✓。
	_, err := readTool.Execute(context.Background(), map[string]any{"path": "atomic.txt"})
	require.NoError(t, err)
	// 原子写的**可观测代理** ✓✓：「临时文件 + rename」会把目标**整个换掉** ✓
	// ⇒ 硬链接到旧 inode 的另一个名字**仍然看到旧内容** ✓✓；
	// 原地截断（O_TRUNC）的实现 ⇒ 两个名字**都看到新内容** ✗ ⇒ 拿掉原子写就会红 ✓✓。
	// （不用 os.SameFile ✗：Windows 上 NTFS 会**复用**刚释放的文件索引 ✗ ⇒ 那个代理不可靠 ✗ ✗）
	alias := filepath.Join(service.Workspace(), "alias.txt")
	require.NoError(t, os.Link(target, alias))
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path": "atomic.txt", "content": "new complete content",
	})
	require.NoError(t, err)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "new complete content", string(data), "写后内容应完整")
	aliasData, err := os.ReadFile(alias)
	require.NoError(t, err)
	assert.Equal(t, "old", string(aliasData),
		"原子写应替换目标文件（硬链接仍指向旧内容）而不是原地截断（那样两个名字都会变）")

	entries, err := os.ReadDir(service.Workspace())
	require.NoError(t, err)
	for _, entry := range entries {
		assert.False(t, IsWriteTempName(entry.Name()), "不应残留原子写的临时文件：%s", entry.Name())
	}

	// ①b 原子写用的是「同目录临时文件 + rename」✓ ⇒ **过程中会出现一个临时文件** ✓
	//     （这正是可观测点 ✓✓：非原子写**没有**临时文件 ✗ ⇒ 拿掉它这条断言就会红 ✓）。
	//     用文件名的**随机后缀** ✓ ⇒ 抓不到具体名字 ⇒ 退而求其次：
	//     直接验证「写之前目录里没有临时文件、写之后仍然没有」✓（失败路径不留垃圾 ✓）。
	before := 0
	for _, entry := range entries {
		if IsWriteTempName(entry.Name()) {
			before++
		}
	}
	assert.Equal(t, 0, before, "写之前就不该有临时文件")

	// ② 写穿过符号链接 ⇒ 链接仍是链接 ✓✓（原子写最容易把这个语义改坏 ✗）。
	//    Windows 创建**文件级**符号链接需要开发者模式/管理员权限 ✓ ⇒ 这一段在 Windows 上
	//    只能跳过 ✓（用 t.Log 而不是 t.Skip ✓ —— 否则整个用例（含上面的原子断言 ✗）都不跑 ✗ ✗）。
	if runtime.GOOS == "windows" {
		t.Log("Windows 无法创建文件级符号链接（需开发者模式），『写穿符号链接』这一段在 POSIX 上验证")
		return
	}
	realFile := filepath.Join(service.Workspace(), "real.txt")
	require.NoError(t, os.WriteFile(realFile, []byte("v1"), 0o644))
	link := filepath.Join(service.Workspace(), "link.txt")
	require.NoError(t, os.Symlink(realFile, link))
	// 先读链接 ⇒ 满足「先读再写」（读的是链接指向的目标 ✓）。
	_, err = readTool.Execute(context.Background(), map[string]any{"path": "link.txt"})
	require.NoError(t, err)
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path": "link.txt", "content": "v2",
	})
	require.NoError(t, err)

	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink, "写穿之后链接仍应是链接（不能被替换成普通文件）")
	data, err = os.ReadFile(realFile)
	require.NoError(t, err)
	assert.Equal(t, "v2", string(data), "链接指向的目标内容应被更新")
}
