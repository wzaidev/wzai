//go:build windows

package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 的 Windows Job Object 进程树管理：
//   - 创建带 KILL_ON_JOB_CLOSE 的 Job Object；
//   - CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP | CREATE_SUSPENDED 启动子进程；
//   - 先 AssignProcessToJobObject 再逐一恢复子进程主线程（ResumeThread）；
//   - 绑定或恢复失败时关闭 Job 并直接终止挂起子进程，避免遗留挂起进程；
//   - 关闭时优先 TerminateJobObject + CloseHandle 原子清理整棵进程树，失败回退 taskkill /T /F。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/maibot/maibot/internal/common/logger"
)

const winResumeThreadFailed = 0xFFFFFFFF

type processTree struct {
	pid int32
	job windows.Handle
}

func (t *processTree) hasJobObject() bool {
	return t != nil && t.job != 0
}

func (t *processTree) processGroupID() int { return 0 }

func createWindowsProcessJob() (windows.Handle, error) {
	handle, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		handle,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(handle)
		return 0, err
	}
	return handle, nil
}

func (t *processTree) attach(pid uint32) bool {
	if t == nil || t.job == 0 {
		return false
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return false
	}
	defer func() {
		if closeErr := windows.CloseHandle(proc); closeErr != nil {
			logger.Get("agent").Warnf("关闭 Windows 进程句柄失败: pid=%d err=%v", pid, closeErr)
		}
	}()
	if err := windows.AssignProcessToJobObject(t.job, proc); err != nil {
		logger.Get("agent").Debugf("绑定 Windows Job Object 失败，将回退 taskkill: pid=%d err=%v", pid, err)
		return false
	}
	return true
}

func resumeProcessThreads(pid uint32) bool {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return false
	}
	resumedAny := false
	failedAny := false
	defer func() {
		if closeErr := windows.CloseHandle(snapshot); closeErr != nil {
			logger.Get("agent").Warnf("关闭 Windows 线程快照句柄失败: pid=%d err=%v", pid, closeErr)
		}
	}()
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, openErr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if openErr != nil {
			failedAny = true
			continue
		}
		prev, resumeErr := windows.ResumeThread(thread)
		if resumeErr != nil || prev == winResumeThreadFailed {
			failedAny = true
		} else {
			resumedAny = true
		}
		if closeErr := windows.CloseHandle(thread); closeErr != nil {
			logger.Get("agent").Warnf("关闭 Windows 线程句柄失败: tid=%d err=%v", entry.ThreadID, closeErr)
		}
		entry.Size = uint32(unsafe.Sizeof(windows.ThreadEntry32{}))
	}
	return resumedAny && !failedAny
}

func terminateProcessByPID(pid uint32) bool {
	proc, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return false
	}
	defer func() {
		if closeErr := windows.CloseHandle(proc); closeErr != nil {
			logger.Get("agent").Warnf("终止后关闭 Windows 进程句柄失败: pid=%d err=%v", pid, closeErr)
		}
	}()
	return windows.TerminateProcess(proc, 1) == nil
}

// closeJob 终止 Job 内整棵进程树并关闭句柄；任一步失败都返回 false 以触发 taskkill 回退。
func (t *processTree) closeJob() bool {
	if t == nil || t.job == 0 {
		return false
	}
	handle := t.job
	t.job = 0
	termErr := windows.TerminateJobObject(handle, 1)
	if termErr != nil {
		logger.Get("agent").Warnf("终止 Windows Job Object 进程树失败: err=%v", termErr)
	}
	closeErr := windows.CloseHandle(handle)
	if closeErr != nil {
		logger.Get("agent").Warnf("关闭 Windows Job Object 句柄失败: err=%v", closeErr)
	}
	return termErr == nil && closeErr == nil
}

func runTaskkillFallback(pid int, timeout time.Duration) {
	if pid <= 0 {
		return
	}
	waitLimit := minDuration(maxDuration(timeout, 2*time.Second), 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "taskkill", "/PID", strconv.Itoa(pid), "/T", "/F")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	err := cmd.Run()
	if ctx.Err() != nil {
		logger.Get("agent").Warnf("taskkill 清理 ACP 进程树超时: pid=%d", pid)
		return
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() != 0 && exitErr.ExitCode() != 128 {
			logger.Get("agent").Warnf("taskkill 清理 ACP 进程树返回非零状态: pid=%d rc=%d", pid, exitErr.ExitCode())
		}
	}
}

func startProcessTree(cmd *exec.Cmd) (*processTree, error) {
	if cmd == nil {
		return nil, errors.New("命令不能为空")
	}
	job, jobErr := createWindowsProcessJob()
	if jobErr != nil {
		logger.Get("agent").Debugf("创建 Windows Job Object 失败，将回退 taskkill: %v", jobErr)
	}
	if job != 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_SUSPENDED,
		}
		if err := cmd.Start(); err != nil {
			_ = windows.CloseHandle(job)
			return nil, err
		}
		pid := cmd.Process.Pid
		tree := &processTree{pid: int32(pid), job: job}
		if tree.attach(uint32(pid)) {
			if !resumeProcessThreads(uint32(pid)) {
				_ = tree.closeJob()
				_ = cmd.Process.Kill()
				_, _ = cmd.Process.Wait()
				return nil, fmt.Errorf("无法恢复已挂起的 ACP 子进程主线程: pid=%d", pid)
			}
			return tree, nil
		}
		// 绑定失败：关闭 Job（空 Job 无副作用），恢复线程后回退 taskkill。
		_ = windows.CloseHandle(job)
		tree.job = 0
		if !resumeProcessThreads(uint32(pid)) {
			terminateProcessByPID(uint32(pid))
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			return nil, fmt.Errorf("无法恢复未绑定 Job 的 ACP 子进程主线程: pid=%d", pid)
		}
		return tree, nil
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &processTree{pid: int32(cmd.Process.Pid)}, nil
}

// cleanupProcess 在父进程等待超时后终止整棵进程树；不阻塞等待退出（由共享收尾流程限时等待）。
func (t *processTree) cleanupProcess(
	proc *os.Process,
	hasExited func() bool,
	waitExit func(time.Duration) bool,
	timeout time.Duration,
) {
	if t == nil {
		return
	}
	if t.job != 0 {
		cleaned := t.closeJob()
		if !cleaned {
			runTaskkillFallback(int(t.pid), timeout)
		}
		return
	}
	runTaskkillFallback(int(t.pid), timeout)
}
