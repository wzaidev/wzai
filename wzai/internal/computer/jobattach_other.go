//go:build !windows

package computer

import (
	"errors"
	"os/exec"
)

// jobHandle 在非 Windows 平台上只是统一接口的空类型；实际进程树由 POSIX 进程组管理。
type jobHandle struct{}

func (j *jobHandle) Close() {}

func (j *jobHandle) Terminate() bool { return false }

// startAndAttachToJob 在非 Windows 平台上直接启动；prepareProcessGroup 已设置进程组。
func startAndAttachToJob(cmd *exec.Cmd) (*jobHandle, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return nil, nil
}

// startAndAttachWith 在非 Windows 平台上是普通启动；没有 Job 可注入。
func startAndAttachWith(
	cmd *exec.Cmd,
	attach func(*exec.Cmd) (*jobHandle, error),
	_ func(*jobHandle) error,
	_ func(*exec.Cmd) error,
) (*jobHandle, error) {
	if cmd == nil {
		return nil, errors.New("命令不能为空")
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if attach == nil {
		return nil, nil
	}
	job, err := attach(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	return job, nil
}

// resumeProcess 在非 Windows 平台上是空操作（只有 Windows 的 CREATE_SUSPENDED
// 流程需要恢复主线程）；bridge.go 的通用启动路径会引用该符号。
func resumeProcess(cmd *exec.Cmd) error { return nil }

// attachToJob 在非 Windows 平台上是**空操作** ✓ ——
//
// POSIX 上已经有等价机制：进程组（`Setpgid` ✓，见 `prepareProcessGroup` ✓）⇒
// `kill(-pgid)` 一次覆盖整组 ✓ ⇒ **不需要 Job Object** ✓。
//
// 返回 nil,nil ✓（调用方据此走 POSIX 的进程组终止路径 ✓）。
func attachToJob(cmd *exec.Cmd) (*jobHandle, error) {
	if cmd == nil || cmd.Process == nil {
		return nil, errors.New("进程尚未启动")
	}
	return nil, nil
}
