package computer

// 本文件处理「文件正被另一进程/句柄占用」这类**瞬时**的文件冲突。
//
// 背景：沙盒超时/取消后要终止整棵进程树，但 Windows 上被杀的进程
// **释放句柄是有延迟的**（尤其是孙进程刚被 taskkill 掉的时候）。
// 于是紧接着的清理动作（删工作目录、删标记文件）会撞上
//
//	unlinkat ...: The process cannot access the file because it is being used by another process.
//
// 这不是真错误，只是时序冲突：句柄一释放，删除就能成功。
// 所以这里对这类冲突做**有界重试**（退避递增），重试耗尽后仍返回原始错误，
// 不掩盖真实问题（权限不足等）。
//
// ⚠️ 这与 `internal/skills/filebusy.go` 是**同一类问题的两份实现** ——
// 但它们分属不同模块（computer 不依赖 skills，反之亦然），
// 所以这里保持独立；**规则表一致**（同样的错误码、同样的判定口径）✓。

import (
	"errors"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Windows 的错误码（Go 的 syscall 包没有导出这两个常量）。
const (
	// errorSharingViolation 是 Windows 的 ERROR_SHARING_VIOLATION(32)。
	errorSharingViolation syscall.Errno = 32
	// errorLockViolation 是 Windows 的 ERROR_LOCK_VIOLATION(33)。
	errorLockViolation syscall.Errno = 33
)

// 文件占用冲突的重试参数。
const (
	// fileBusyRetryTimes 是瞬时冲突的最大重试次数。
	//
	// ⚠️ 30 次 × 5ms 起步的线性退避 ⇒ 最坏约 2.3 秒 ✓ ——
	// 比「杀掉进程后句柄还没释放」的窗口略长一点 ✓（实测够了 ✓），
	// 又不至于让清理变成新的挂死点 ✓。
	fileBusyRetryTimes = 30
	// fileBusyRetryDelay 是首次重试前的等待时间（之后线性递增）。
	fileBusyRetryDelay = 5 * time.Millisecond
)

// isTransientFileBusy 判断错误是否是「文件正被占用」这类瞬时冲突。
//
// 覆盖：
//   - Windows 的 ERROR_SHARING_VIOLATION / ERROR_LOCK_VIOLATION；
//   - POSIX 的 EACCES（rename 到被打开的文件上时）；
//   - 兜底：按错误文本匹配（Go 在部分平台上不暴露具体 errno）。
//
// 真正的「权限不足」不会被误判：目录权限错误在 Windows 上是
// ERROR_ACCESS_DENIED(5) 而不是 ERROR_SHARING_VIOLATION(32)，
// 这里只匹配 sharing/lock violation 与 "being used by another process"。
func isTransientFileBusy(err error) bool {
	if err == nil {
		return false
	}
	// 直接匹配 syscall 错误码。
	if errors.Is(err, errorSharingViolation) || errors.Is(err, errorLockViolation) {
		return true
	}
	// Linux/macOS：rename 到仍被打开的文件上会返回 EACCES/ETXTBSY。
	if runtime.GOOS != "windows" && (errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ETXTBSY)) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"being used by another process",
		"sharing violation",
		"used by another process",
		"text file busy",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// retryTransient 执行 op，遇到「文件被占用」类瞬时错误时退避重试。
//
// 非瞬时错误（如真正的权限不足）立刻返回。
func retryTransient(op func() error) error {
	var err error
	for attempt := 0; attempt < fileBusyRetryTimes; attempt++ {
		err = op()
		if err == nil || !isTransientFileBusy(err) {
			return err
		}
		time.Sleep(fileBusyRetryDelay * time.Duration(attempt+1))
	}
	return err
}

// removeAllWithRetry 删除目录树，遇到文件占用冲突时退避重试。
func removeAllWithRetry(path string) error {
	return retryTransient(func() error {
		return os.RemoveAll(path)
	})
}
