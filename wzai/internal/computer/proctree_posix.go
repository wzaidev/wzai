//go:build !windows

package computer

import (
	"os/exec"
	"syscall"
	"time"
)

// prepareProcessGroup 让子进程成为新进程组的组长，
// 这样 kill(-pgid) 才能一次干掉整棵进程树。
func prepareProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// terminateProcessTreePlatform 在 POSIX 上按“父进程 → 进程组 → 强杀”的顺序收尾。
//
// 1. 先只对父进程发 SIGTERM（自管理进程需要机会优雅退出）；
// 2. 等一个 grace 窗口；
// 3. 再对整个进程组发 SIGTERM —— 子孙与父进程同组，一次信号全部覆盖；
// 4. 再等一个窗口；
// 5. 仍不退出就强杀整组。
func terminateProcessTreePlatform(cmd *exec.Cmd) {
	pid := cmd.Process.Pid
	// 1. 先只对父进程发 SIGTERM。
	_ = syscall.Kill(pid, syscall.SIGTERM)
	time.Sleep(processTreeTermGrace)
	// 2. 再对整个进程组发 SIGTERM（子孙同组）。
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	time.Sleep(processTreeTermGrace)
	// 3. 仍不退出就强杀整组。
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
