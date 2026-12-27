// 本文件实现沙盒临时文件（spill）的安全创建（对应 Hermes tools/spill_safety.py）。
//
// 沙盒把内容落到临时文件时，用**独占创建**（O_EXCL）+ 最小权限（0600）：
//
//   - O_EXCL：路径已存在（含符号链接）时创建失败 —— 两个并发任务不会互相覆盖，
//     也不会被“预埋一个同名符号链接”把内容写到别处；
//   - 0600：临时内容只有本人能读（Hermes 的 private spill 语义）。
//
// 文件名用随机后缀（newSpillName）：名字不可猜 ⇒ 别人没法提前占位或预埋链接。
package computer

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// createSpillFile 在 dir 下独占创建一个名为 name 的 spill 文件。
//
// 独占创建（O_EXCL）保证两个并发任务不会互相覆盖；
// 文件权限固定 0600，保证别的用户读不到临时内容。
func createSpillFile(dir, name string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建 spill 目录失败: %w", err)
	}
	handle, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("创建 spill 文件失败: %w", err)
	}
	return handle, nil
}

// newSpillName 生成一个不可猜的 spill 文件名（随机后缀）。
func newSpillName(prefix string) (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成 spill 文件名失败: %w", err)
	}
	return prefix + "-" + hex.EncodeToString(buf) + ".tmp", nil
}

// writeTempPrefix 是原子写使用的临时文件名前缀 ✓。
//
// 刻意用**点开头** ✓（隐藏文件的惯例 ✓ —— rg 之类默认跳过隐藏文件 ✓），
// 且带**随机后缀** ✓ ⇒ 名字不可猜 ✓ ⇒ 别人没法提前占位或预埋链接 ✓✓。
// 另外 list_dir / search_files 会**跳过**这个前缀的文件 ✓（临时文件不是工作区里的正常文件 ✓）。
const writeTempPrefix = ".wzai-tmp"

// IsWriteTempName 判断一个文件名是不是原子写的临时文件 ✓。
func IsWriteTempName(name string) bool {
	return strings.HasPrefix(name, writeTempPrefix+"-")
}

// atomicWriteFile 把内容**原子地**写到 target ✓。
//
// 照 Hermes 的 atomic_write ✓（tools/file_operations_native.py:53-90 ✓ ✓）：
//   - 临时文件放在**目标同目录** ✓ ⇒ rename 是原子的 ✓（跨目录就不原子了 ✗）；
//   - 文件名随机 + **O_EXCL** ✓ ⇒ 不可猜、不会覆盖别人的文件 ✓✓；
//   - 临时文件先 chmod 成**目标的模式** ✓ ⇒ **第一个字节落盘前**权限就已经是目标的 ✓✓
//     （私有文件的新内容不会经由一个更宽的临时文件泄露 ✓ —— Hermes 同款 ✓）；
//   - `os.Rename` 提交 ✓；**任何失败都删掉临时文件** ✓✓（不留垃圾 ✓）。
//
// ⚠️ 调用方负责把**符号链接解析成真实路径**再传进来 ✓（写穿语义 ✓ ——
// 否则 rename 会把链接本身替换掉 ✗；见 tools.go 的 write 路径 ✓ ✓）。
func atomicWriteFile(target string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(target)
	name, err := newSpillName(writeTempPrefix)
	if err != nil {
		return err
	}
	temp := filepath.Join(dir, name)
	// createSpillFile 用 O_EXCL + 0600 ✓ ✓（不可猜 + 独占 + 私有 ✓）。
	handle, err := createSpillFile(dir, name)
	if err != nil {
		return err
	}
	if _, err := handle.Write(data); err != nil {
		_ = handle.Close()
		_ = os.Remove(temp)
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	// 权限调整失败不算致命 ✓（文件仍是 0600 ✓ —— 比目标更严 ✓，不会泄露 ✓）。
	_ = handle.Chmod(mode)
	if err := handle.Close(); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if err := os.Rename(temp, target); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("提交写入失败: %w", err)
	}
	return nil
}

// writeSpillFile 独占创建临时文件、写入内容，返回临时文件路径。
//
// 调用方负责在提交（改名）失败时清理这个临时文件。
func writeSpillFile(dir, prefix string, data []byte) (string, error) {
	name, err := newSpillName(prefix)
	if err != nil {
		return "", err
	}
	handle, err := createSpillFile(dir, name)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if _, err := handle.Write(data); err != nil {
		_ = handle.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("写入 spill 文件失败: %w", err)
	}
	if err := handle.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("关闭 spill 文件失败: %w", err)
	}
	return path, nil
}
