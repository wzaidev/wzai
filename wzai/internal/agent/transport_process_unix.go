//go:build !windows

package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 的 POSIX 进程组清理：
//   - start_new_session（Go: SysProcAttr.Setsid）启动独立会话/进程组；
//   - 记录 pgid=子进程 pid，即使父进程提前退出也按进程组清理残留的 MCP 后代进程；
//   - 先 SIGTERM 进程组 → 等待/宽限 → SIGKILL 进程组；
//   - killpg 失败或父进程仍存活时回退 terminate → 等待 → kill。

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

type processTree struct {
	pid  int32
	pgid int
}

func (t *processTree) hasJobObject() bool { return false }

func (t *processTree) processGroupID() int {
	if t == nil {
		return 0
	}
	return t.pgid
}

func startProcessTree(cmd *exec.Cmd) (*processTree, error) {
	if cmd == nil {
		return nil, errors.New("命令不能为空")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	return &processTree{pid: int32(pid), pgid: pid}, nil
}

func (t *processTree) cleanupProcess(
	proc *os.Process,
	hasExited func() bool,
	waitExit func(time.Duration) bool,
	timeout time.Duration,
) {
	if t == nil || t.pgid <= 0 {
		return
	}
	pgid := t.pgid
	groupAlive := false
	killpgFailed := false
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err == nil {
		groupAlive = true
	} else if errors.Is(err, syscall.ESRCH) {
		groupAlive = false
	} else {
		killpgFailed = true
	}
	if groupAlive {
		if !hasExited() {
			waitExit(minDuration(maxDuration(timeout, 100*time.Millisecond), 1500*time.Millisecond))
		} else {
			// 父进程已退但子进程组仍在，短暂宽限后再检查组是否清空。
			time.Sleep(minDuration(maxDuration(timeout, 50*time.Millisecond), 300*time.Millisecond))
		}
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if (killpgFailed || !hasExited()) && !hasExited() && proc != nil {
		_ = proc.Signal(syscall.SIGTERM)
		waitExit(minDuration(maxDuration(timeout, 100*time.Millisecond), time.Second))
		if !hasExited() {
			_ = proc.Kill()
		}
	}
}
