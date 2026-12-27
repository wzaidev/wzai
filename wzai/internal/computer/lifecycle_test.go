// 本文件覆盖电脑沙盒服务的生命周期语义：
//   - Stop 会终止正在执行的命令（服务停止后不应还有子进程在跑）。
package computer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStopCancelsRunningCommand 验证 Stop 会取消正在执行的命令。
//
// 回归背景：Stop 之前只把服务标记为 closed 并持久化状态，
// 正在执行的子进程会继续运行（还能继续改写工作目录里的文件），
// 服务已经停止但命令没停，属于真实缺陷。
func TestStopCancelsRunningCommand(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 60)

	done := make(chan error, 1)
	go func() {
		_, err := service.RunCommand(context.Background(), blockUntilFileCommand(t, service, neverGate(service)))
		done <- err
	}()

	// 命令执行期间 cmdMu 会被持有，用它判断命令确实已经启动。
	require.Eventually(t, func() bool {
		if service.cmdMu.TryLock() {
			service.cmdMu.Unlock()
			return false
		}
		return true
	}, 10*time.Second, 20*time.Millisecond, "命令应已启动")
	// 等夹具的「已就绪」信号（不睡固定秒数）：没有这一步，Stop 可能在
	// `cmd.Start()` 之前发生 ⇒ 命令在栅栏放下之后才被拉起 ⇒ 永远等不到取消。
	waitForFile(t, readyMarker(service), 10*time.Second)

	require.NoError(t, service.Stop(context.Background()))

	select {
	case err := <-done:
		require.Error(t, err, "Stop 之后命令应返回错误")
		assert.Contains(t, err.Error(), "取消", "错误信息应说明命令被取消")
	case <-time.After(10 * time.Second):
		t.Fatal("Stop 之后命令仍未返回（子进程没有被终止）")
	}

	// 服务停止后不应再接受新命令。
	_, err := service.RunCommand(context.Background(), quickCommand())
	require.Error(t, err, "停止后不应再执行命令")
}
