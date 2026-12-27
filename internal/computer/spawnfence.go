// 本文件实现“收尾栅栏”（对应 Hermes tools/environments/base.py:63-121 的
// `_exit_fenced` / `_spawns_in_flight` / `kill_live_foreground_processes` ✓ ✓）。
//
// Hermes 的确切语义 ✓✓：
//   - `_exit_fenced` ✓：一个**单向**开关 —— 抬起后不再允许新的前台命令 spawn ✓✓
//     （base.py:63,71-72 ✓）；
//   - `_spawns_in_flight` ✓：登记“**已经过了栅栏检查**、子进程可能已经活着、
//     但还没登记进在跑列表”的那个窗口 ✓✓（base.py:64,69-73 ✓）；
//   - 收尾时（base.py:110-121 ✓）：**先抬起栅栏** ✓ ⇒ **再等在途 spawn 落定** ✓
//     （上限 `_HARD_KILL_BUDGET_S = 0.5` 秒 ✓✓）⇒ **然后才拍快照并杀** ✓
//     ⇒ **快照前后起的命令都跑不掉** ✓✓✓（“那个时刻前后起的命令都跑不掉” ✓✓）。
//
// 我们的对应物 ✓：
//   - 登记点 = `cmd.Start()` 前后 ✓✓（internal/computer/bridge.go ✓✓）；
//   - 栅栏在**杀树之前**抬起 ✓ ⇒ 等在途 spawn 落定 ✓ ⇒ 然后杀 ✓⇒
//     ⇒ **收尾期间不会有命令溜进杀不掉的窗口** ✓✓；
//   - ⚠️ 与 Hermes 的一处**必要差异** ✓：Hermes 的栅栏是**单向**的 ✓
//     （因为它紧接着 `os._exit` ✓✓）；我们**不会退出** ✓ ⇒ 所以栅栏是**成对**的 ✓
//     （杀完就放下 ✓ ⇒ 沙盒继续可用 ✓✓）。
package computer

import (
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// spawnBarrierBudget 是栅栏等待在途 spawn 的**上限** ✓
// （照抄 Hermes 的 `_HARD_KILL_BUDGET_S = 0.5` 秒 ✓✓）。
//
// ⚠️ 必须**有界** ✓ ⇒ 栅栏不会变成新的挂死点 ✓✓（等不到就放行 ✓ ⇒ 但要记日志 ✓✓）。
const spawnBarrierBudget = 500 * time.Millisecond

// spawnFence 是“在途 spawn 登记 + 收尾栅栏” ✓。
type spawnFence struct {
	mu       sync.Mutex
	depth    int           // 栅栏抬起次数（成对进出 ✓ ✓）
	inFlight int           // 已过栅栏检查、尚未落定的 spawn 数 ✓
	drained  chan struct{} // inFlight 归零时关闭 ✓ ✓
	log      *logger.Logger
}

// newSpawnFence 创建空的栅栏 ✓。
func newSpawnFence(log *logger.Logger) *spawnFence {
	return &spawnFence{log: log}
}

// beginSpawn 登记一次“在途 spawn” ✓。
//
// 返回 false 表示栅栏正抬起 ⇒ **拒绝这次 spawn** ✓✓
// （对应 Hermes 的 `_exit_fenced` 检查 ✓ base.py:71-72 ✓ ✓）。
func (f *spawnFence) beginSpawn() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.depth > 0 {
		return false
	}
	if f.inFlight == 0 {
		f.drained = make(chan struct{})
	}
	f.inFlight++
	return true
}

// endSpawn 结束一次“在途 spawn”登记 ✓（子进程已起、可被杀 ✓✓）。
func (f *spawnFence) endSpawn() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inFlight > 0 {
		f.inFlight--
	}
	if f.inFlight == 0 && f.drained != nil {
		close(f.drained)
		f.drained = nil
	}
}

// raise 抬起栅栏并**有界等待**在途 spawn 落定 ✓。
//
// 返回 (是否等到清零, 实际等了多久) ✓✓：
//   - 等不到 ⇒ 调用方**必须记日志** ✓✓（不能静默 ✗✗）；
//   - 等待**有上限** ✓ ⇒ 不会变成新的挂死点 ✓✓。
func (f *spawnFence) raise(budget time.Duration) (bool, time.Duration) {
	f.mu.Lock()
	f.depth++
	ch := f.drained
	f.mu.Unlock()
	if ch == nil {
		// 没有在途 spawn ✓ ⇒ 已经是干净的 ✓✓。
		return true, 0
	}
	start := time.Now()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-ch:
		return true, time.Since(start)
	case <-timer.C:
		waited := time.Since(start)
		// 等不到 ⇒ **不能静默** ✓✓：必须留下日志 ✓（对应 Hermes 的硬杀预算说明 ✓
		// “it never blocks past _HARD_KILL_BUDGET_S” ✓ —— 但 Hermes 那边也没有日志 ✗ ⇒
		// 我们比它多这一层可观测性 ✓✓）。
		if f.log != nil {
			f.log.Warnf("收尾栅栏等待在途命令落定超时（等了 %v，上限 %v）："+
				"可能仍有命令刚启动，继续杀进程树", waited, budget)
		}
		return false, waited
	}
}

// lower 放下栅栏 ✓（我们的栅栏是成对的 ✓ —— 杀完之后沙盒继续可用 ✓✓）。
func (f *spawnFence) lower() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.depth > 0 {
		f.depth--
	}
}
