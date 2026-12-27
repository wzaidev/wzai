package computer

// 本文件钉住「收尾栅栏的生命周期」✓ ——
// **栅栏必须成对**：抬起 ⇒ 杀树 ⇒ **放下** ✓ ⇒ **沙盒继续可用** ✓✓。
//
// ⚠️ **这个 bug 是跨功能交互才暴露的** ✓ ——
// 单独测「超时」✓ 与单独测「栅栏」✓ 都发现不了 ✓ ⇒
// ⇒ **一个命令超时之后，紧接着的下一个命令被拒了** ✗✗
// （错误：「沙盒正在收尾，暂不接受新命令」✗ ⇒ **栅栏还抬着**就返回了 ✗）。
//
// ⇒ **根因** ✓：`ctx.Done()` 与 `watcherDone` **同时**就绪时 ✓ ⇒ select 选了 `ctx.Done()` 分支 ✓ ⇒
// ⇒ 栅栏被抬起 ✓ ⇒ 而 `cmd.Wait()` **在杀树完成之前**就返回了 ✓ ⇒
// ⇒ **函数带着「栅栏还抬着」的状态返回** ✗✗ ⇒ ⇒ **下一个命令立刻被拒** ✗✗✗。
//
// ⇒ **修法** ✓：主流程**等看门狗 goroutine 收尾完**再返回 ✓（`<-watcherFinished` ✓）✓。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCommandAfterTimeoutIsAccepted 验证：
// 一个命令超时之后，**紧接着的下一个命令仍然能被接受** ✓（不被「正在收尾」拒掉 ✓）。
func TestCommandAfterTimeoutIsAccepted(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 5)

	_, err := service.RunCommand(context.Background(), slowCommand())
	require.Error(t, err, "慢命令必须超时")

	// ⚠️ **紧接着**跑下一个命令 ✓ —— 不 sleep、不轮询 ✓ ⇒
	// ⇒ 这正是原来会炸的那个窗口 ✓ ✓。
	result, err := service.RunCommand(context.Background(), quickCommand())
	require.NoError(t, err,
		"超时之后沙盒必须仍然可用（栅栏必须已经放下）")
	require.NotNil(t, result)
	assert.Equal(t, 0, result.ExitCode)
}

// TestFenceIsLoweredAfterTimeoutReturns 验证：
// 超时命令**返回之后**，栅栏必须是**放下的**状态 ✓ ⇒
// ⇒ 下一个 `beginSpawn` 必须被允许 ✓✓。
func TestFenceIsLoweredAfterTimeoutReturns(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 5)

	_, err := service.RunCommand(context.Background(), slowCommand())
	require.Error(t, err)

	// 直接问栅栏本身 ✓（不靠「下一个命令有没有被拒」间接推断 ✓ ✓）。
	allowed := service.fence.beginSpawn()
	assert.True(t, allowed, "超时命令返回后栅栏必须已经放下（否则下一个命令会被拒）")
	if allowed {
		service.fence.endSpawn()
	}
}
