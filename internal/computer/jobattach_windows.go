//go:build windows

package computer

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

var procNtResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// startAndAttachToJob 启动一个 Windows 命令，并在它执行第一条指令前完成 Job 绑定。
func startAndAttachToJob(cmd *exec.Cmd) (*jobHandle, error) {
	return startAndAttachWith(cmd, attachToJob, nil, resumeProcess)
}

// startAndAttach 把启动流程拆开一个 beforeResume 接缝，供行为测试观察
// “已绑定、尚未执行”的关键状态；生产路径总是直接恢复。
func startAndAttach(
	cmd *exec.Cmd,
	beforeResume func(*jobHandle) error,
	resume func(*exec.Cmd) error,
) (*jobHandle, error) {
	return startAndAttachWith(cmd, attachToJob, beforeResume, resume)
}

// startAndAttachWith 是启动 + Job 绑定的可测试核心。
func startAndAttachWith(
	cmd *exec.Cmd,
	attach func(*exec.Cmd) (*jobHandle, error),
	beforeResume func(*jobHandle) error,
	resume func(*exec.Cmd) error,
) (*jobHandle, error) {
	if cmd == nil {
		return nil, errors.New("命令不能为空")
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	// Job 不可用绝不能恢复执行：taskkill /T 只能遍历仍可达的父子链，
	// 已 reparent 的孙进程在原理上就补不回来。此时进程仍挂起，直接终止。
	job, err := attach(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("进程树隔离失败（不降级执行）: %w", err)
	}
	cleanup := func() {
		// 主线程从未恢复，因此此时不可能有用户代码派生的后代；
		// 直接终止父进程即可，Job 终止作为成功绑定后的第一道动作。
		if !job.Terminate() {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		job.Close()
	}
	if beforeResume != nil {
		if err := beforeResume(job); err != nil {
			cleanup()
			return nil, err
		}
	}
	if resume == nil {
		resume = resumeProcess
	}
	if err := resume(cmd); err != nil {
		cleanup()
		return nil, err
	}
	return job, nil
}

// resumeProcess 恢复 CREATE_SUSPENDED 进程。进程尚未恢复，不能执行退出指令；
// 在绑定后短暂打开 PROCESS_SUSPEND_RESUME 句柄并立即关闭，兼容根模块的 Go 1.24。
func resumeProcess(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return errors.New("进程尚未启动")
	}
	handle, err := windows.OpenProcess(windows.PROCESS_SUSPEND_RESUME, false, uint32(cmd.Process.Pid))
	if err != nil {
		return fmt.Errorf("打开待恢复进程失败: %w", err)
	}
	defer windows.CloseHandle(handle)
	status, _, _ := procNtResumeProcess.Call(uintptr(handle))
	if status != 0 {
		return fmt.Errorf("NtResumeProcess 失败: %w", windows.NTStatus(status))
	}
	return nil
}

// attachToJob 把尚未恢复的子进程挂进一个新的 Job Object。
//
// ⚠️ **失败必须返回错误** ✓✓ —— `taskkill /T` 不是可靠降级：
// 它按“创建时父子关系”遍历，父进程先退出后已 reparent 的孙进程**够不着**。
// 旧实现把挂载失败降级成 taskkill，会让沙盒在嵌套 Job / 权限受限环境里
// 悄悄失去进程树终止边界 ✗✗。
//
// ⚠️ ⚠️ **绝不能把宿主自己挂进这个 Job** ✓✓ ——
// 这个 Job 设了 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` ✓ ⇒
// 关 Job 就会杀掉里面**所有**进程 ✓ ⇒ 如果宿主自己也在里面 ⇒
// **宿主会被自杀** ✗✗（实测：测试进程直接被终止 ⇒ 整个测试二进制死掉 ✓）。
// ⇒ 这里**只挂子进程** ✓✓。
func attachToJob(cmd *exec.Cmd) (*jobHandle, error) {
	if cmd == nil || cmd.Process == nil {
		return nil, errors.New("进程尚未启动")
	}
	job, err := createJobObject()
	if err != nil {
		return nil, fmt.Errorf("创建 Job Object 失败: %w", err)
	}
	if err := assignProcessToJob(job, uint32(cmd.Process.Pid)); err != nil {
		job.Close()
		return nil, fmt.Errorf("进程挂到 Job Object 失败: %w", err)
	}
	return job, nil
}
