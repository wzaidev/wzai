// 本文件实现“写入/读取目标必须是普通文件”的校验
// （对应 Hermes tools/file_operations.py:647 的 “not a regular file” 拒绝 ✓ ✓）。
//
// 为什么需要 ✓：FIFO / 设备文件 / 套接字上做 `os.ReadFile` 或 `os.OpenFile(O_WRONLY)`
// 会**永久阻塞** ✓✗ —— 工具调用不返回 ⇒ 整个代理卡死 ✓✗。
//
// 两个容易搞错的点 ✓✓：
//
//  1. **必须用 Lstat，不能用 Stat** ✓ —— Stat 会**跟随符号链接** ✓，
//     那样“链接指向 FIFO”就会被当成普通文件放过去 ✗✗ ⇒ 链接指向 FIFO 时照样卡死 ✗。
//  2. **链接本身不是普通文件，但链接不该被一刀切拒掉** ✓ —— 我们支持**写穿符号链接** ✓✓
//     （Hermes 同款 ✓ tools/file_operations_native.py:64 ✓）。
//     ⇒ 所以语义是：**目标是链接 ⇒ 跟随它，判它的目标** ✓✓；
//     **目标本身是 FIFO/设备 ⇒ 拒** ✓✓。
package computer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// sameFileVersion 判断读前读后的文件版本是否一致 ✓✓
// （Hermes 的 stable 判据的等价物 ✓ —— tools/file_operations.py:550-583 ✓ ✓：
// 读前读后各取一次版本 ✓，一致才算这次读“稳定” ✓✓）。
//
// ⚠️ 我们只比 **大小 + mtime** ✓（Go 没有可移植的 ctime ✓✓）；
// **故意不比 inode** ✓ —— Windows 上 NTFS 会复用刚释放的文件索引 ✗✗ ⇒ 比了会误判 ✓✓。
func sameFileVersion(before, after os.FileInfo) bool {
	if before == nil || after == nil {
		return false
	}
	return before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

// resolveRegularTarget 解析目标路径并确认最终目标是**普通文件**。
//
// allowMissing = true 时（写入路径 ✓）允许目标**不存在** ✓ —— 新建文件 ✓；
// allowMissing = false 时（读取路径 ✓）不存在即报错 ✓。
//
// 返回 (最终要操作的路径, 目标的 stat（不存在时为 nil）, 错误) ✓：
//   - 目标**不是**链接 ⇒ 返回原路径 ✓；
//   - 目标是**符号链接** ⇒ 跟随它（写穿语义 ✓），返回**解析后的真实路径** ✓✓
//     （调用方写它 ⇒ 链接本身保留 ✓，链接指向的内容被更新 ✓ ✓）；
//   - 悬空链接 ⇒ 解析它的父目录 ✓，保留“写穿并创建目标”的语义 ✓✓；
//   - 最终目标是目录 / FIFO / 设备 / 套接字 ⇒ **拒绝** ✓✓。
func resolveRegularTarget(full string, allowMissing bool) (string, os.FileInfo, error) {
	// Lstat：只看链接**本身**，不跟随 ✓✓（Stat 会跟随 ⇒ 链接指向 FIFO 就漏了 ✗✗）。
	info, err := os.Lstat(full)
	if err != nil {
		if allowMissing && os.IsNotExist(err) {
			return full, nil, nil
		}
		return "", nil, err
	}
	target := full
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, resolveErr := filepath.EvalSymlinks(full)
		if resolveErr != nil {
			if !allowMissing {
				return "", nil, fmt.Errorf("解析符号链接失败: %w", resolveErr)
			}
			// 悬空链接 ⇒ 解析它的父目录 ✓，保留“写穿并创建目标”的语义 ✓✓。
			dir, dirErr := filepath.EvalSymlinks(filepath.Dir(full))
			if dirErr != nil {
				return "", nil, fmt.Errorf("解析符号链接失败: %w", resolveErr)
			}
			resolved = filepath.Join(dir, filepath.Base(full))
			if _, statErr := os.Lstat(resolved); statErr != nil && os.IsNotExist(statErr) {
				return resolved, nil, nil
			}
		}
		// 解析后再看目标**本身**（此时已经不是链接了 ✓）。
		targetInfo, statErr := os.Stat(resolved)
		if statErr != nil {
			if allowMissing && os.IsNotExist(statErr) {
				return resolved, nil, nil
			}
			return "", nil, fmt.Errorf("读取链接目标失败: %w", statErr)
		}
		info = targetInfo
		target = resolved
	}
	if info.IsDir() {
		return "", nil, errors.New("目标路径是目录")
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("目标不是普通文件（%s）：拒绝读写 FIFO、设备文件等特殊文件",
			filepath.Base(full))
	}
	return target, info, nil
}
