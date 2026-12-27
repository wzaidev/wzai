package computer

// 本文件钉住 `RunCommand` 的**排队锁与超时时钟的次序** ✓ ——
//
// ⚠️ 这是一个**真 bug**（本仓库抓到过），它只在「负载高 / 前一条命令收尾慢」时
// 才表现为**偶发失败**：`TestRunCommandStillWorksAfterTimeout` 偶发红，
// 报的是「第二条命令也超时了」（`context deadline exceeded`）。
//
// 根因：原来先 `context.WithTimeout(ctx, timeout)` **再** `s.cmdMu.Lock()`。
// 于是「排队等前一条命令收尾」的时间**也算进了本条命令的超时预算** ⇒
// 前一条命令超时收尾（或负载高时收尾慢）⇒ 本条命令**还没启动就已经超时** ⇒
// 沙盒看起来「又坏了」。
//
// 语义对照：超时要表达的是「这条命令**执行**了多久」，不是「它在队列里等了多久」。
//
// ⚠️⚠️ **本文件的第一版「反向验证」是失败的** ✓ —— 值得记下来 ✓：
// 我最初写成「排队等够 budget+1.5s ⇒ 放行第一条 ⇒ 断言第二条成功」✓ ⇒
// **摘掉修复后它居然还是绿的** ✗✗ ⇒ 差点把一个**假护栏**留在仓库里 ✓✓。
//
// **为什么它抓不到** ✓✓：
// ①快命令（`echo hi`）**几十毫秒就退出** ✓ ⇒ 即使 ctx **早已过期** ✓，
//   它照样「成功」✗（`execute` 只在**收尾时**看 `ctx.Err()` ✓，
//   而 `cmd.Wait()` 早就返回了 ✓ ⇒ **ctx 过期不会让快命令失败** ✗）；
// ②`waitForQueued` 只证明「锁被占着」✗ ⇒ **不证明**第二条**已经走到**锁上 ✗。
//
// ⇒ **真正承重的断言是「第二条的**执行时长**」** ✓✓：
// 用**慢命令**当被观测对象 ✓ + 断言它的 `DurationMs` ≈ budget ✓ ⇒
// 与机器负载**无关** ✓（机器慢只会让墙钟变长 ✓，不会让执行时长变短 ✓）。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockUntilFileCommand 返回一条「阻塞到指定文件出现为止」的命令。
//
// ⚠️⚠️ **`cmd` 里的 `&` 是「后台」而不是「顺序」** ✓✓（本轮踩过 ✓）：
// `cmd /c "echo ready>ready.txt & for /L ..."` ⇒ `for` 循环变成**后台作业** ✓
// ⇒ `cmd` **立刻返回** ✓ ⇒ **命令根本没阻塞** ✗ ⇒ 整个夹具失效 ✗✗。
//
// ⇒ **正解** ✓：写成**一个 `.cmd` 脚本文件** ✓ ⇒ 脚本里**换行 = 顺序执行** ✓
// ⇒ 每一行都是**前台** ✓ ⇒ 阻塞 ✓✓。
// 然后 `cmd /c <脚本路径>` ✓（**前台**阻塞 ✓）。
func blockUntilFileCommand(t *testing.T, service *Service, gate string) string {
	t.Helper()
	dir := service.Workspace()
	script := filepath.Join(dir, "block_until_gate.cmd")
	body := "@echo off\r\n" +
		"echo ready>ready.txt\r\n" +
		":wait\r\n" +
		"if exist \"" + gate + "\" exit /b 0\r\n" +
		"ping -n 2 127.0.0.1 >nul\r\n" +
		"goto wait\r\n"
	require.NoError(t, os.WriteFile(script, []byte(body), 0o644))
	return `cmd /c "` + script + `"`
}

// neverGate 返回一个**永远不会出现**的 gate 路径 ✓。
//
// ⇒ 用它构造「永远阻塞」的命令 ✓（用于取消 / 超时用例 ✓）⇒
// 命令会一直等下去 ⇒ 直到被取消或超时收尾 ✓。
func neverGate(service *Service) string {
	return filepath.Join(service.Workspace(), "never-happens.gate")
}

// TestQueuedCommandTimeoutStartsWhenItStartsRunning 验证：
// 排队等待前一条命令收尾的时间**不算进**本条命令的超时预算。
//
// ➞ **复现的正是生产上那个形态** ✓✓：
//   - 第一条：慢命令 ⇒ 它**自己超时**（t≈budget）⇒ 自行释放 `cmdMu` ✓；
//   - 第二条：慢命令 ⇒ **排在它后面** ✓ ⇒ t≈budget 才拿到锁 ✓。
//
// ⇒ **承重断言** ✓✓：第二条的**执行时长** ≈ budget ✓：
//   - 正确实现（时钟在拿到锁之后起）⇒ 它跑满 budget 才被超时打断 ✓ ⇒ ≈ budget ✓；
//   - 错误实现（时钟在提交时起）⇒ 它**一拿到锁就过期** ⇒ ≈ 0 ✗ ⇒ **变红** ✓✓。
//
// ⚠️ 这正是 `TestRunCommandStillWorksAfterTimeout` 的**精确化版本** ✓ ——
// 那条用例只断言「第二条**成功**」（而快命令在过期 ctx 下也会成功 ✗ ⇒ 抓不到 ✗）；
// **本用例换成慢命令 + 断言执行时长** ✓ ⇒ **抓得住** ✓✓。
func TestQueuedCommandTimeoutStartsWhenItStartsRunning(t *testing.T) {
	const budget = 3 * time.Second

	service := newHardeningServiceWithTimeout(t, budget.Seconds())

	// 第一条：慢命令 ⇒ 必然超时 ⇒ 自行释放 cmdMu ✓。
	firstDone := make(chan error, 1)
	go func() {
		_, err := service.RunCommand(context.Background(), slowCommand())
		firstDone <- err
	}()

	// 确认第一条**确实已经在跑**（占着 cmdMu ✓）。
	waitForQueued(t, service)

	// 第二条：慢命令 ⇒ 排在第一条后面 ✓。
	type outcome struct {
		res *Result
		err error
	}
	secondDone := make(chan outcome, 1)
	go func() {
		res, err := service.RunCommand(context.Background(), slowCommand())
		secondDone <- outcome{res: res, err: err}
	}()

	// 第一条必然因超时失败（它自己 30 秒的寿命 > budget ✓）。
	firstErr := <-firstDone
	require.Error(t, firstErr, "第一条命令应因超时失败")
	require.ErrorIs(t, firstErr, context.DeadlineExceeded)

	// 第二条也必须因超时失败 —— 但它**应当拿满自己的 budget** ✓。
	got := <-secondDone
	require.Error(t, got.err, "第二条命令也应因超时失败")
	assert.ErrorIs(t, got.err, context.DeadlineExceeded)
	require.NotNil(t, got.res, "超时也应返回已捕获的部分结果")

	// ⚠️ **承重断言** ✓✓：**执行时长**必须**接近 budget** ✓（而不是「一拿到锁就失败」✗）。
	//
	// ⚠️ **为什么用 `Result.DurationMs` 而不是墙钟** ✓✓：
	// 墙钟会把**排队时间**也算进去 ✗ ⇒ 两种实现下墙钟都差不多 ✗ ⇒ **抓不到** ✗。
	// 而 `DurationMs` 是 `execute` **内部**测的**纯执行时长** ✓ ⇒
	//   - 正确实现 ⇒ 它跑满 budget 才被超时打断 ✓ ⇒ DurationMs ≈ budget ✓；
	//   - 错误实现 ⇒ 它**一拿到锁就过期** ⇒ **几乎立刻**结束 ✗ ⇒ DurationMs ≈ 0 ✗
	//     ⇒ 断言变红 ✓✓。
	//
	// ⇒ **这条断言与机器负载无关** ✓✓（执行时长由沙盒自己的时钟测 ✓）。
	assert.Greater(t, got.res.DurationMs, int64(budget*7/10/time.Millisecond),
		"第二条命令必须拿到**完整**的 timeout 预算（执行时长应接近 %v），"+
			"而不是一拿到锁就失败（DurationMs=%d）", budget, got.res.DurationMs)
	assert.Less(t, got.res.DurationMs, int64(budget*4/time.Millisecond),
		"第二条的执行时长不应远超预算（说明预算口径不对）：DurationMs=%d", got.res.DurationMs)
}

// TestStopDoesNotCancelQueuedCommandViaOthersCancel 验证：
// Stop 只会取消**当前正在执行**的那条命令 ——
// 排队中的命令不是被别人已登记的取消函数「顺带取消」的。
func TestStopDoesNotCancelQueuedCommandViaOthersCancel(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 60)

	firstDone := make(chan error, 1)
	go func() {
		_, err := service.RunCommand(context.Background(), blockUntilFileCommand(t, service, neverGate(service)))
		firstDone <- err
	}()
	waitForFile(t, readyMarker(service), 10*time.Second)

	// 第二条排着队；执行 Stop（它取消的是第一条登记的 cancel）。
	type outcome struct {
		res *Result
		err error
	}
	secondDone := make(chan outcome, 1)
	go func() {
		res, err := service.RunCommand(context.Background(), quickCommand())
		secondDone <- outcome{res: res, err: err}
	}()
	waitForQueued(t, service)

	require.NoError(t, service.Stop(context.Background()))

	firstErr := <-firstDone
	require.Error(t, firstErr, "第一条命令应被取消")
	assert.ErrorIs(t, firstErr, context.Canceled)

	// 第二条必须**拒绝**而不是「执行后报取消」—— 停止之后不应再有命令执行。
	got := <-secondDone
	require.Error(t, got.err, "Stop 之后排队的命令必须被拒绝")
	assert.Nil(t, got.res, "被拒绝的命令不应返回结果")
	assert.Contains(t, got.err.Error(), "沙盒",
		"排队的命令应因服务已停止而被拒绝")
	assert.False(t, errors.Is(got.err, context.Canceled),
		"排队的命令不是被别人的取消函数取消的，而是拿到执行权后发现服务已关")
}

// waitForQueued 等到 service.cmdMu **确实被占着**（= 有命令持有它 ✓）。
//
// ⚠️ 用它代替「sleep 固定几秒」✓ —— 与 §182 的教训一致 ✓
// （「等夹具就绪」必须与机器负载无关 ✓）。
func waitForQueued(t *testing.T, service *Service) {
	t.Helper()
	require.Eventually(t, func() bool {
		if service.cmdMu.TryLock() {
			service.cmdMu.Unlock()
			return false
		}
		return true // 拿不到锁 ⇒ 有人在用 ⇒ 队列里确实有东西在等
	}, 5*time.Second, 10*time.Millisecond,
		"应当有命令持有 cmdMu（否则第二条不是在排队）")
}
