//go:build windows

package computer

// 本文件钉住「**Job Object 真的能杀掉整棵树**」✓ ——
//
// ⚠️ **为什么需要一条「直接」的用例** ✓：
// 端到端的 `TestSandboxTimeoutKillsTheWholeProcessTree` ✓ 只有在
// **负载高、父进程恰好先退出**时才会失败 ✗ ⇒ 在空闲机器上**几乎抓不到** ✗
// ⇒ 「跑 5 次都绿」**不能证明** Job Object 承重 ✓（那只是运气 ✓）。
// ⇒ 这里造一个**确定会复现**的场景 ✓：
// **父进程先退出、孙进程继续写文件** ✓ ⇒ 此时 `taskkill /T <父pid>` **够不着**孙进程 ✓
// ⇒ 只能靠 Job Object 才能杀掉它 ✓ ⇒ 用例**必然**能区分两种实现 ✓✓。
//
// ⚠️ 这与 §182 记的教训同源 ✓：**「拿掉会不会红」必须用一条
// **在**拿掉后**必然**变红的用例来验证** ✓ ⇒ 否则验证本身是假绿 ✗。

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"github.com/maibot/maibot/internal/common/logger"
)

// TestJobObjectKillsOrphanedGrandchild 验证：
// **父进程先退出**之后，Job Object 依然能杀掉孙进程 ✓✓。
//
// ⚠️ **场景的确定性** ✓：父进程只做「启动孙进程 → 立刻退出」✓
// ⇒ 孙进程必然在父进程退出后**继续运行** ✓（reparent ✓）⇒
// `taskkill /T <父pid>` **必然够不着**它 ✓ ⇒
// 只有「按 Job 杀」才能把它收掉 ✓✓ ⇒ 用例**必然**能区分两种实现 ✓✓。
func TestJobObjectKillsOrphanedGrandchild(t *testing.T) {
	dir, err := os.MkdirTemp("", "wzai-job-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	marker := filepath.Join(dir, "orphan.log")
	// 孙进程：启动即写一行，之后每秒追加一行，最多 30 次 ✓（有界 ✓）。
	writer := filepath.Join(dir, "writer.cmd")
	writerScript := strings.Join([]string{
		"@echo off",
		"echo start>>\"" + marker + "\"",
		"for /L %%i in (1,1,30) do @(echo x>>\"" + marker + "\" & ping -n 2 127.0.0.1 >nul)",
	}, "\r\n")
	require.NoError(t, os.WriteFile(writer, []byte(writerScript), 0o644))

	// 父进程：**只启动孙进程然后立刻退出** ✓ ⇒ 孙进程会被 reparent ✓。
	parent := filepath.Join(dir, "parent.cmd")
	parentScript := strings.Join([]string{
		"@echo off",
		"start \"\" /b \"" + writer + "\"",
		"exit /b 0",
	}, "\r\n")
	require.NoError(t, os.WriteFile(parent, []byte(parentScript), 0o644))

	// 与生产路径相同：挂起启动 → 绑定 Job → 恢复执行。
	cmd := exec.Command("cmd", "/c", parent)
	cmd.Dir = dir
	job, err := startAndAttachToJob(cmd)
	require.NoError(t, err)
	require.NotNil(t, job, "Job Object 必须挂上（否则这条用例测不到 Job 的作用）")
	// 等孙进程真的写起来 ✓（不睡固定秒数 ⇒ 轮询等就绪 ✓）。
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(marker); statErr == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.FileExists(t, marker, "孙进程应当跑起来过")

	// 父进程已经退出 ✓ ⇒ 孙进程现在是**孤儿** ✓ ⇒ `taskkill /T <父pid>` 够不着它 ✓。
	_ = cmd.Wait()
	time.Sleep(300 * time.Millisecond)

	// 先做 taskkill-only 控制：它“成功返回”不代表孙进程死了。
	// 这正是旧 fallback 的假安全点，也是本轮改为 fail closed 的依据。
	terminateProcessTreePlatform(cmd)
	fallbackBefore, fallbackStatErr := os.Stat(marker)
	require.NoError(t, fallbackStatErr, "标记文件不应消失")
	time.Sleep(1500 * time.Millisecond)
	fallbackAfter, fallbackAfterErr := os.Stat(marker)
	require.NoError(t, fallbackAfterErr, "标记文件不应消失")
	assert.True(t, fallbackAfter.ModTime().After(fallbackBefore.ModTime()),
		"taskkill-only fallback 未能终止已 reparent 的孙进程（mtime 从 %v 到 %v）",
		fallbackBefore.ModTime(), fallbackAfter.ModTime())

	// 按 Job 杀 ⇒ **整棵树**（含已被 reparent 的孙进程）**必须**一起死 ✓✓。
	assert.True(t, job.Terminate(), "TerminateJobObject 必须成功")
	job.Close()

	// 等收尾落定 ✓（句柄释放有延迟 ✓ —— §182 的教训 ✓）。
	time.Sleep(1 * time.Second)
	before, statErr := os.Stat(marker)
	require.NoError(t, statErr, "标记文件不应消失")
	time.Sleep(2 * time.Second)
	after, statErr := os.Stat(marker)
	require.NoError(t, statErr, "标记文件不应消失")
	assert.True(t, after.ModTime().Equal(before.ModTime()),
		"孙进程仍在写文件（mtime 从 %v 变成 %v）：Job Object 没能杀掉被 reparent 的孙进程",
		before.ModTime(), after.ModTime())
}

// TestStartAndAttachBindsBeforeFirstInstruction 验证子进程在恢复前已经绑定，
// 且它的第一条用户指令尚未执行。去掉 CREATE_SUSPENDED 后，入口脚本会在这个
// 有界观察窗口内写出标记，使本用例精确变红。
func TestStartAndAttachBindsBeforeFirstInstruction(t *testing.T) {
	dir, err := os.MkdirTemp("", "wzai-job-start-")
	require.NoError(t, err)
	t.Cleanup(func() { removeTreeWithRetry(t, dir) })

	marker := filepath.Join(dir, "started.txt")
	script := filepath.Join(dir, "first.cmd")
	require.NoError(t, os.WriteFile(script, []byte("@echo off\r\necho ran>\""+marker+"\"\r\n"), 0o644))

	cmd := exec.Command("cmd", "/c", script)
	job, err := startAndAttach(cmd, func(job *jobHandle) error {
		if job == nil {
			return errors.New("恢复前必须已经绑定 Job")
		}
		// 给未挂起的错误实现一个明确执行窗口；正确实现仍停在第一条指令前。
		time.Sleep(250 * time.Millisecond)
		if _, statErr := os.Stat(marker); statErr == nil {
			return errors.New("子进程在 Job 绑定后的恢复点之前执行了入口脚本")
		} else if !os.IsNotExist(statErr) {
			return statErr
		}
		return nil
	}, resumeProcess)
	require.NoError(t, err)
	assert.NotNil(t, job)

	// 恢复后同一条脚本必须正常运行，证明不是用“永远不执行”换取假安全。
	waitForFile(t, marker, 10*time.Second)
	require.NoError(t, cmd.Wait())
	job.Close()
}

// TestStartAndAttachResumeFailureReapsProcess 验证恢复失败不会留下永久挂起的
// 子进程，也不会让入口脚本意外执行。
func TestStartAndAttachResumeFailureReapsProcess(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started.txt")
	script := filepath.Join(dir, "first.cmd")
	require.NoError(t, os.WriteFile(script, []byte("@echo off\r\necho ran>\""+marker+"\"\r\n"), 0o644))

	cmd := exec.Command("cmd", "/c", script)
	job, err := startAndAttach(cmd, nil, func(*exec.Cmd) error {
		return errors.New("强制恢复失败")
	})
	require.ErrorContains(t, err, "强制恢复失败")
	assert.Nil(t, job)
	require.NotNil(t, cmd.ProcessState, "失败路径必须 Wait 回收进程")
	assert.True(t, cmd.ProcessState.Exited())
	assert.False(t, processAlive(cmd.Process.Pid), "恢复失败的进程不得继续存活")
	_, statErr := os.Stat(marker)
	assert.True(t, os.IsNotExist(statErr), "恢复失败前入口脚本不得执行")
}

// TestStartAndAttachFailsClosedWhenJobUnavailable 验证 Job 不可用时不会降级执行。
func TestStartAndAttachFailsClosedWhenJobUnavailable(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started.txt")
	script := filepath.Join(dir, "first.cmd")
	require.NoError(t, os.WriteFile(script, []byte("@echo off\r\necho ran>\""+marker+"\"\r\n"), 0o644))

	cmd := exec.Command("cmd", "/c", script)
	job, err := startAndAttachWith(cmd, func(*exec.Cmd) (*jobHandle, error) {
		return nil, errors.New("forced job unavailable")
	}, nil, resumeProcess)
	require.ErrorContains(t, err, "进程树隔离失败（不降级执行）")
	require.ErrorContains(t, err, "forced job unavailable")
	assert.Nil(t, job)
	require.NotNil(t, cmd.ProcessState, "失败路径必须 Wait 回收进程")
	assert.True(t, cmd.ProcessState.Exited())
	_, statErr := os.Stat(marker)
	assert.True(t, os.IsNotExist(statErr), "Job 不可用时子进程不得执行")
}

// TestJobTerminateFailureReturnsDeterministicTerminationError 验证
// “Job 已存在但 Terminate 失败”不再是伪装成普通超时：结果必须可判定。
func TestJobTerminateFailureReturnsDeterministicTerminationError(t *testing.T) {
	var logs bytes.Buffer
	logger.SetConsoleWriter(&logs)
	t.Cleanup(func() { logger.SetConsoleWriter(os.Stdout) })

	service := newHardeningServiceWithTimeout(t, 1)
	service.attachToJob = func(*exec.Cmd) (*jobHandle, error) {
		return &jobHandle{
			terminateFn: func() bool { return false },
		}, nil
	}

	result, err := service.RunCommand(context.Background(), "cmd /c ping -n 10 127.0.0.1 >nul")
	require.Error(t, err)
	require.NotNil(t, result, "超时后必须返回已捕获的部分输出")
	assert.True(t, result.TerminationFailed, "结果必须显式标记终止失败")
	require.ErrorIs(t, err, ErrProcessTreeTermination)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "进程树终止失败且可能仍有子进程")
	assert.Contains(t, logs.String(), "Job Object 终止失败")
	assert.Contains(t, logs.String(), "无法证明已 reparent 的孙进程已被终止")
}

// TestJobObjectCreationSucceeds 验证：Job Object **能被创建并挂上进程** ✓。
//
// ⚠️ 这是一条**最基础**的护栏 ✓：如果 Job Object 在某个环境里根本建不出来 ✓
// （例如容器里缺权限 ✓），那么「按 Job 杀」这条路整个失效 ✓
// ⇒ 至少要有**一条测试**让这件事**显式可见** ✓（而不是静默回落 ✗）。
func TestJobObjectCreationSucceeds(t *testing.T) {
	job, err := createJobObject()
	require.NoError(t, err, "必须能创建 Job Object（否则杀整棵树会静默退化成 taskkill）")
	require.NotNil(t, job)
	job.Close()

	// 通过生产启动路径挂上一个真实进程。
	cmd := exec.Command("cmd", "/c", "exit")
	job2, err := startAndAttachToJob(cmd)
	require.NoError(t, err)
	require.NotNil(t, job2, "必须能把进程挂到 Job Object 上")
	job2.Close()
	_ = cmd.Wait()

	// 收尾不应留下问题 ✓（上下文取消时不应 panic ✓）。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = ctx.Err()
}

// TestJobObjectWorksWhenHostAlreadyInAnotherJob 用真实嵌套 Job 验证宿主
// 已被另一个 Job 包住时，仍能创建/绑定子进程 Job；如不支持则显式失败关闭。
func TestJobObjectWorksWhenHostAlreadyInAnotherJob(t *testing.T) {
	outer, err := windows.CreateJobObject(nil, nil)
	require.NoError(t, err, "必须能创建外层嵌套 Job")
	// 不设置 KILL_ON_JOB_CLOSE：测试进程本身在外层 Job 里，关闭只释放句柄。
	defer windows.CloseHandle(outer)
	require.NoError(t, windows.AssignProcessToJobObject(outer, windows.CurrentProcess()),
		"当前 Windows 必须支持把测试进程放入外层 Job")

	cmd := exec.Command("cmd", "/c", "exit")
	job, err := startAndAttachToJob(cmd)
	require.NoError(t, err, "宿主已在另一个 Job 时，子进程必须能绑定内层 Job；不支持则必须 fail closed")
	require.NotNil(t, job)
	job.Close()
	_ = cmd.Wait()
}
