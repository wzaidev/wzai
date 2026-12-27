// 本文件覆盖命令执行的**收尾栅栏**（对应 Hermes tools/environments/base.py:63-121 的
// `_exit_fenced` / `_spawns_in_flight` / `kill_live_foreground_processes` ✓ ✓）。
//
// 栅栏要解决的事 ✓✓：超时/取消收尾时，**恰好正在启动**的命令不能从杀树的窗口里溜掉 ✓✓。
// Hermes 的做法 ✓：先抬起**单向栅栏**（不再允许新 spawn ✓）⇒ 再**有界等待**在途 spawn
// 落定（上限 `_HARD_KILL_BUDGET_S = 0.5` 秒 ✓）⇒ 然后才拍快照并杀 ✓✓✓。
//
// 两条夹具 ✓✓：
//   - ① 端到端 ✓：命令刚起就被超时 ⇒ 孙进程也得被杀干净 ✓✓（回归护栏 ✓）；
//   - ② 栅栏本身 ✓：等不到时**有界返回** ✓ + **有日志** ✓ ⇒ **不静默** ✓✓。
package computer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSpawnInFlightIsRegisteredBeforeTimeoutKill 验证“命令刚起就被超时”这条路径：
//
//   - 孙进程必须被杀干净 ✓✓（进程树收尾没被栅栏改坏 ✓）；
//   - 栅栏的在途计数必须**归零** ✓✓（没漏登记 ✓）—— 这一条很关键 ✓：
//     如果 endSpawn 漏了 ⇒ 计数只增不减 ⇒ 之后每次收尾都会**超时** ⇒
//     于是下一条断言（栅栏超时要有日志 ✓✓）就会跨用例暴露出来 ✓✓。
func TestSpawnInFlightIsRegisteredBeforeTimeoutKill(t *testing.T) {
	command, marker := newTreeFixture(t)
	// 超时 1 秒 < 父进程寿命（约 8 秒）⇒ 一定是被超时打断 ✓✓。
	service := newHardeningServiceWithTimeout(t, 1)

	result, err := service.RunCommand(context.Background(), command)
	require.Error(t, err, "命令应因超时失败")
	require.NotNil(t, result, "超时也应返回已捕获的部分结果")
	require.True(t, errors.Is(err, context.DeadlineExceeded),
		"错误应包装 context.DeadlineExceeded，实际：%v", err)

	// 孙进程确实跑起来过 ✓（否则后面的比较没有意义 ✓）。
	waitForFile(t, marker, 10*time.Second)
	// 孙进程也被杀掉 ✓✓（整棵进程树都被收掉 ✓）。
	assertWriterStopped(t, marker)

	// 栅栏计数归零 ✓✓：没有漏掉“在途 spawn”的登记 ✓。
	service.fence.mu.Lock()
	inFlight := service.fence.inFlight
	service.fence.mu.Unlock()
	assert.Equal(t, 0, inFlight, "在途 spawn 计数应归零（否则之后的收尾会一直超时）")
}

// TestExitBarrierIsBoundedAndLogsWhenItTimesOut 验证栅栏**等不到**时的行为：
//
//   - **有界返回** ✓✓（不会变成新的挂死点 ✗✗）；
//   - **有日志** ✓✓（不静默 ✗✗ —— 等不到必须让人看见 ✓）。
func TestExitBarrierIsBoundedAndLogsWhenItTimesOut(t *testing.T) {
	// 捕获日志输出 ✓✓（logger.SetConsoleWriter ✓）。
	var buf bytes.Buffer
	logger.SetConsoleWriter(&buf)
	t.Cleanup(func() { logger.SetConsoleWriter(os.Stdout) })

	fence := newSpawnFence(logger.Get("computer"))
	// 模拟一个“永远落定不了”的在途 spawn ✓✓（等价于 cmd.Start() 卡住 ✗）。
	require.True(t, fence.beginSpawn(), "正常情况下应允许登记在途 spawn")

	// 预算给 200ms ✓（生产值是 spawnBarrierBudget=500ms ✓ ✓）。
	budget := 200 * time.Millisecond
	start := time.Now()
	drained, waited := fence.raise(budget)
	elapsed := time.Since(start)

	assert.False(t, drained, "等不到时应明确返回“未排空”")
	assert.Less(t, elapsed, budget+2*time.Second, "栅栏必须有界返回，不能变成挂死点")
	assert.GreaterOrEqual(t, waited, budget, "应至少等满预算才返回")
	// ⚠️ **不能静默** ✓✓：必须留下日志 ✓。
	assert.Contains(t, buf.String(), "收尾栅栏", "栅栏等不到时必须记日志（不能静默）")
	assert.Contains(t, buf.String(), "在途命令落定超时", "日志应说明是等在途命令落定超时")

	// 栅栏抬起期间**新的 spawn 必须被拒** ✓✓（Hermes 的 _exit_fenced 语义 ✓）。
	assert.False(t, fence.beginSpawn(), "栅栏抬起期间不应再允许新的 spawn")

	// 放下栅栏后恢复正常 ✓✓（我们的栅栏是成对的 ✓ —— 沙盒要继续可用 ✓）。
	fence.endSpawn()
	fence.lower()
	assert.True(t, fence.beginSpawn(), "栅栏放下后应重新允许 spawn")
	fence.endSpawn()
}
