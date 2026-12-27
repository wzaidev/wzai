// 本文件覆盖沙盒命令的**进程树**终止（对应 Hermes tools/process_registry_termination.py）。
//
// 夹具说明：命令会派生一个**子孙进程**，子孙每 200ms 往一个文件里追加一行。
// 超时/取消之后断言“子孙不再写文件”，即整棵进程树都被收掉了。
//
// 夹具刻意是**有界**的（父进程最多活约 8 秒、子孙最多写 50 次）：
// 即使进程树终止失效，测试也只是断言失败，不会把整个测试套件挂住 ——
// 不要用“活很久的进程”当夹具。
package computer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTreeFixture 构造“父进程 + 周期性写文件的子孙进程”夹具。
//
// 返回给沙盒执行的命令，以及子孙进程写入的标记文件路径。
func newTreeFixture(t *testing.T) (command, marker string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "wzai-computer-tree-")
	require.NoError(t, err, "创建夹具目录失败")
	// ⚠️ 夹具目录**不交给 t.TempDir() 管** ✓：进程树被杀之后句柄释放有延迟 ✓
	// ⇒ t.TempDir() 的自动清理会撞上 sharing violation ✗ ⇒ 用例假红 ✗✗。
	// ⇒ 改成手动目录 + 有界重试删除 ✓（removeTreeWithRetry ✓）。
	t.Cleanup(func() { removeTreeWithRetry(t, dir) })
	marker = filepath.Join(dir, "writer.log")

	if runtime.GOOS == "windows" {
		// 子孙进程：启动即写一行，之后每秒追加一行，最多 30 次（约 30 秒）。
		//
		// 刻意用纯 cmd（而不是 PowerShell）：cmd 启动是毫秒级的，
		// PowerShell 在机器繁忙时启动要好几秒，会让夹具“还没写起来就被超时杀掉”
		// —— 那是夹具的时序问题，不是被测行为。
		writer := filepath.Join(dir, "writer.cmd")
		writerScript := strings.Join([]string{
			"@echo off",
			"echo start>>\"" + marker + "\"",
			"for /L %%i in (1,1,30) do @(echo x>>\"" + marker + "\" & ping -n 2 127.0.0.1 >nul)",
		}, "\r\n")
		require.NoError(t, os.WriteFile(writer, []byte(writerScript), 0o644))

		// 父进程：启动子孙后自己最多活约 8 秒（ping -n 9）。
		parent := filepath.Join(dir, "parent.cmd")
		parentScript := strings.Join([]string{
			"@echo off",
			"start \"\" /b \"" + writer + "\"",
			"ping -n 9 127.0.0.1 >nul",
		}, "\r\n")
		require.NoError(t, os.WriteFile(parent, []byte(parentScript), 0o644))
		return "cmd /c " + parent, marker
	}

	sh, err := exec.LookPath("sh")
	require.NoError(t, err, "找不到 sh，无法构造夹具")

	writer := filepath.Join(dir, "writer.sh")
	writerScript := strings.Join([]string{
		"#!/bin/sh",
		"echo start >> '" + marker + "'",
		"i=0",
		"while [ $i -lt 50 ]; do",
		"  echo x >> '" + marker + "'",
		"  sleep 0.2",
		"  i=$((i+1))",
		"done",
	}, "\n")
	require.NoError(t, os.WriteFile(writer, []byte(writerScript), 0o644))

	// 父进程：后台启动子孙后自己最多活约 8 秒。
	parent := filepath.Join(dir, "parent.sh")
	parentScript := strings.Join([]string{
		"#!/bin/sh",
		"'" + sh + "' '" + writer + "' &",
		"sleep 8",
	}, "\n")
	require.NoError(t, os.WriteFile(parent, []byte(parentScript), 0o644))
	return sh + " " + parent, marker
}

// waitForFile 等标记文件出现，返回文件信息。
func waitForFile(t *testing.T, path string, timeout time.Duration) os.FileInfo {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		info, err := os.Stat(path)
		if err == nil {
			return info
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("标记文件 %s 在 %s 内始终没有出现：夹具可能没有启动", path, timeout)
	return nil
}

// removeTreeWithRetry 删除目录树，遇到「文件正被占用」的瞬时冲突时退避重试。
//
// ⚠️ **为什么需要它** ✓：进程树被杀之后，Windows 上被杀的进程**释放句柄有延迟** ✓
// ⇒ `t.TempDir()` 的自动清理（RemoveAll）会撞上
// 「The process cannot access the file because it is being used by another process」✗
// ⇒ 表现为**用例失败**，但**被测行为其实是对的**（树确实被杀掉了 ✓）。
// ⇒ 这正是「夹具时序问题 ≠ 被测行为问题」那条教训的又一次实例 ✓✓。
func removeTreeWithRetry(t *testing.T, path string) {
	t.Helper()
	if err := removeAllWithRetry(path); err != nil {
		t.Logf("删除 %s 失败（不影响断言）：%v", path, err)
	}
}

// assertWriterStopped 断言子孙进程已经不再写标记文件。
//
// 基线 mtime 取自**命令返回之后**：命令返回只说明父进程结束了，
// 进程树的收尾（Windows 的 taskkill / POSIX 的进程组信号）可能还在进行 ——
// 所以先等一小会儿让收尾落定，再取基线，否则会把“收尾过程中的最后一次写入”
// 误判成“子孙还活着”。
func assertWriterStopped(t *testing.T, marker string) {
	t.Helper()
	time.Sleep(1 * time.Second)
	before, err := os.Stat(marker)
	require.NoError(t, err, "标记文件不应消失")

	time.Sleep(2 * time.Second)
	after, statErr := os.Stat(marker)
	require.NoError(t, statErr, "标记文件不应消失")
	assert.True(t, after.ModTime().Equal(before.ModTime()),
		"子孙进程仍在写文件（mtime 从 %v 变成 %v）：进程树没有被终止",
		before.ModTime(), after.ModTime())
}

// TestSandboxTimeoutKillsTheWholeProcessTree 验证超时会终止**整棵进程树**：
// 不只是直接子进程，shell 派生的孙进程也必须一起死掉
// （否则它们会继续运行、继续改写工作目录里的文件）。
func TestSandboxTimeoutKillsTheWholeProcessTree(t *testing.T) {
	command, marker := newTreeFixture(t)
	// 超时 5 秒 < 父进程寿命（约 8 秒），确保是超时触发而不是命令自己结束。
	service := newHardeningServiceWithTimeout(t, 5)

	result, err := service.RunCommand(context.Background(), command)
	require.Error(t, err, "命令应因超时失败")
	require.NotNil(t, result, "超时也应返回已捕获的部分结果")
	require.True(t, errors.Is(err, context.DeadlineExceeded), "错误应包装 context.DeadlineExceeded，实际：%v", err)

	// 标记文件出现说明子孙进程确实跑起来过（否则后面的 mtime 比较没有意义）。
	waitForFile(t, marker, 10*time.Second)
	assertWriterStopped(t, marker)
}

// TestSandboxCancelKillsTheWholeProcessTree 验证取消同样会终止整棵进程树。
func TestSandboxCancelKillsTheWholeProcessTree(t *testing.T) {
	command, marker := newTreeFixture(t)
	// 超时给足（60 秒），确保是取消触发而不是超时触发。
	service := newHardeningServiceWithTimeout(t, 60)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type outcome struct {
		result *Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := service.RunCommand(ctx, command)
		done <- outcome{result: result, err: err}
	}()

	// 先等子孙进程真的写起来（机器繁忙时夹具启动会慢），再取消。
	waitForFile(t, marker, 15*time.Second)
	cancel()

	select {
	case got := <-done:
		require.Error(t, got.err, "命令应因取消失败")
		require.NotNil(t, got.result, "取消也应返回已捕获的部分结果")
		require.True(t, errors.Is(got.err, context.Canceled), "错误应包装 context.Canceled，实际：%v", got.err)
	case <-time.After(10 * time.Second):
		t.Fatal("取消之后命令仍未返回")
	}

	assertWriterStopped(t, marker)
}
