//go:build windows

package computer

// 本文件用 **Windows Job Object** 终止进程树 ✓ ——
//
// ⚠️ **为什么不能只靠 `taskkill /T`** ✓✓：
// `taskkill /T` 是按**父子关系**遍历的 ✓ ⇒ 它只能杀掉
// 「**在调用那一刻还能从父进程走到**」的那些后代 ✓
// ⇒ **父进程一旦先退出**（或被杀掉），它与孙进程之间的父子链就断了 ✗
// ⇒ taskkill 找不到孙进程 ⇒ 返回 128 ⇒ **孙进程继续活着** ✗✗
// （实测抓到过：`TestSandboxTimeoutKillsTheWholeProcessTree` 报
// 「子孙进程仍在写文件」✓ —— 树没被杀掉 ✗ ⇒ 而孙进程还能继续改写工作目录 ✗✗）。
//
// ⇒ **Job Object 的语义完全不同** ✓✓：
// 把子进程放进一个 Job ⇒ **它的所有后代自动继承这个 Job** ✓
// ⇒ 即使父进程先死，**孙进程仍在 Job 里** ✓ ⇒ `TerminateJobObject` 一次性全杀 ✓✓
// ⇒ **不依赖任何父子关系** ✓ ⇒ 这才是「杀整棵树」的可靠语义 ✓。
//
// ⚠️ 这与 Hermes 的 `process_registry_termination.py` 的目标一致 ✓
// （Hermes 在 POSIX 用进程组 ✓；Windows 上 Job Object 就是对应的机制 ✓）。

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// jobHandle 持有一个 Job Object 句柄。
type jobHandle struct {
	handle windows.Handle
	// terminateFn 是测试注入点；nil 时使用真实 TerminateJobObject。
	// 生产路径不设置，避免把行为拆成难以审计的两套语义。
	terminateFn func() bool
	// killOnClose 标记这个 Job 是否带 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` ✓。
	//
	// ⚠️ **为什么要有这个开关** ✓✓：带该属性时，**关闭 Job 句柄会杀掉
	// Job 里的所有进程** ✓ ⇒ 于是「关 Job」不再是一个「无害的释放」✗
	// ⇒ 正常路径上关它会**误杀**（或额外等待）✗（实测踩过 ✓）。
	// ⇒ 拆成两个动作 ✓：
	//   - `Terminate()`：**显式**杀掉整棵树 ✓（超时/取消路径用 ✓）；
	//   - `Close()`：**只关句柄** ✓（正常路径用 ✓ ⇒ 不误杀 ✓）。
	killOnClose bool
}

// Close 关闭 Job 句柄（**不杀进程** ✓）。
//
// ⚠️ 与 `Terminate()` 分开 ✓ —— 「释放句柄」与「杀进程」是两件事 ✓
// （混在一起会误杀 ✗ —— 实测踩过 ✓）。
func (j *jobHandle) Close() {
	if j == nil || j.handle == 0 {
		return
	}
	if j.killOnClose {
		// ⚠️ 该 Job 带「关闭即杀」⇒ 关它会杀进程 ⇒ **先解除该属性** ✓
		// （`SetInformationJobObject` 把 LimitFlags 清零即可 ✓）。
		clearKillOnClose(j)
	}
	windows.CloseHandle(j.handle)
	j.handle = 0
}

// Terminate 终止 Job 里的**所有**进程（不依赖父子关系 ✓）。
func (j *jobHandle) Terminate() bool {
	if j == nil || j.handle == 0 {
		return false
	}
	if j.terminateFn != nil {
		return j.terminateFn()
	}
	return windows.TerminateJobObject(j.handle, 1) == nil
}

// createJobObject 创建带「关闭即杀」属性的 Job Object。
//
// ⚠️ `BreakawayOk` **不设置** ✓ ⇒ 子进程**不能**脱离 Job ✓
// ⇒ 树**跑不掉** ✓✓（这正是「杀整棵树」要保证的 ✓）。
func createJobObject() (*jobHandle, error) {
	handle, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		handle,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		windows.CloseHandle(handle)
		return nil, err
	}
	return &jobHandle{handle: handle, killOnClose: true}, nil
}

// clearKillOnClose 解除 Job 的「关闭即杀」属性 ✓。
//
// ⚠️ **为什么需要它** ✓✓：`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` ✓ ⇒
// 关句柄就**杀掉所有进程** ✓ ⇒ 「正常路径释放句柄」会**误杀** ✗
// （实测踩过：一条 25ms 的快命令被拖到超时 ✗）。
// ⇒ 正常路径先**清掉这个标志** ✓ ⇒ 再关句柄 ⇒ **只释放，不杀** ✓✓。
func clearKillOnClose(job *jobHandle) {
	if job == nil || job.handle == 0 {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	// 读回当前设置 ⇒ 只清掉 KILL_ON_JOB_CLOSE 这一位 ⇒ 其余保持不变 ✓。
	if err := windows.QueryInformationJobObject(
		job.handle,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		nil,
	); err != nil {
		return
	}
	info.BasicLimitInformation.LimitFlags &^= windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, _ = windows.SetInformationJobObject(
		job.handle,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
}

// assignProcessToJob 把尚未恢复的 CREATE_SUSPENDED 进程挂到 Job 上。
// 绑定发生在任何用户指令之前；句柄只在这个挂起窗口内短暂持有并立即关闭，
// 从而兼容根模块的 Go 1.24（不使用 go1.26 才加入的 os.Process.WithHandle）。
// Windows 8+ 支持嵌套 Job：宿主已在别的 Job 里时，实际是否可用仍以
// AssignProcessToJobObject 的返回为准；失败必须 fail closed。
func assignProcessToJob(job *jobHandle, pid uint32) error {
	if job == nil || job.handle == 0 {
		return windows.ERROR_INVALID_PARAMETER
	}
	handle, err := windows.OpenProcess(
		windows.PROCESS_TERMINATE|windows.PROCESS_SET_QUOTA,
		false,
		pid,
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	return windows.AssignProcessToJobObject(job.handle, handle)
}
