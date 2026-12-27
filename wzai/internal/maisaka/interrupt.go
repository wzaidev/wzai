package maisaka

// 本文件实现**回合级打断**（对应 Hermes tools/interrupt.py 的中断位）。
//
// 动机：今天用户中止一次回复只能靠 `/clear` —— 那会把**会话历史一起丢掉** ✗；
// Hermes 的 `/stop` 只停**当前回合**、**保留会话** ✓。
//
// 语义（与 Hermes interrupt.py 对齐）：
//   - 中断位是**会话级**的：打断 A 会话不影响 B 会话 ✓；
//   - 置位 / 查询 / 清除在**同一把锁**下完成 ⇒ 状态迁移是原子的 ✓，
//     不会出现「刚清完又被旧请求置上位」✗；
//   - 置位时带上**原因**（用户可见的安全措辞），供查询与审计 ✓。
//
// 与 Hermes 的差别（口径不同，不是缺陷）：
//   - Hermes 的中断位挂在**线程**上（thread ident），因为它的网关一个进程跑很多
//     agent；Go 侧 Maisaka Runtime 本身就是**一会话一实例**，所以按**会话 ID**
//     登记等效，且天然做了会话隔离 ✓。
//   - Hermes 还有「让位（yield）」与「清理旧位（clear_current_thread_interrupt）」
//     两个更细的机制；Go 侧本轮只做**回合级打断位**，其余由推理引擎侧按需消费。

import (
	"strings"
	"sync"
	"time"
)

// interruptEntry 是单个会话的中断位。
type interruptEntry struct {
	// interrupted 是中断位。
	interrupted bool
	// reason 是用户可见的中断原因（空串表示未知）。
	reason string
	// at 是中断发生的时间（零值表示未中断）。
	at time.Time
	// gen 是**代编号**：每次置位或清除都 +1。
	//
	// 用途：让「在清除之前发起、在清除之后才落地的」旧中断请求**作废** ✗
	// （对应 Hermes 里「旧位不得复活」的语义）——
	// 调用方先拿 CurrentInterruptGen，再在干完活后用
	// InterruptTurnIfCurrent 落地；期间若有人 ClearInterrupt，gen 就变了 ⇒
	// 这次落地被拒绝 ⇒ 「刚清完又被旧请求置上位」不会发生 ✓。
	gen uint64
}

// interruptRegistry 是**全局**的会话级中断位登记表。
//
// 为什么是全局表而不是 Runtime 字段：
// 打断命令（`.stop`）是从**宿主**（wzai 插件）发进来的，
// 宿主拿到的是「会话 ID」，不一定持有该会话的 Runtime 实例；
// 按会话 ID 登记 ⇒ 置位与查询都不需要实例句柄 ✓。
// Runtime 侧的 rt.IsInterrupted() 只是按自己的会话 ID 查这张表 ✓。
//
// ⚠️ 一把锁保护全部 ⇒ 置位/查询/清除**全局原子** ✓。
type interruptRegistryTable struct {
	sync.Mutex
	entries map[string]*interruptEntry
}

// interruptRegistry 是全局登记表实例。
var interruptRegistry = &interruptRegistryTable{
	entries: make(map[string]*interruptEntry),
}

// defaultInterruptReason 是没有给出具体原因时的默认措辞。
//
// 只说「用户请求中断」，**不复述用户原文** ⇒ 不会把敏感内容带进日志/审计 ✓
// （对齐 Hermes interrupt.py:22 的口径）。
const defaultInterruptReason = "用户请求中断当前回合"

// InterruptTurn 置位某会话的**回合级中断位**。
//
// 语义：
//   - 只影响该会话 ⇒ 别的会话照常跑 ✓；
//   - **不清历史** —— 会话上下文原样保留 ✓（这是它与 `/clear` 的根本区别）；
//   - reason 是**用户可见**的中断原因；空串时用默认措辞。
//
// 置位后由推理引擎侧在安全点检查（见 ReasoningEngine.RunCycle 的发送前闸）。
func InterruptTurn(sessionID, reason string) {
	InterruptTurnWithGen(sessionID, reason)
}

// InterruptTurnWithGen 置位中断位，并返回置位后的**代编号**。
//
// 返回的 gen 可以交给 InterruptTurnIfCurrent 做「延迟落地且不复活旧位」。
func InterruptTurnWithGen(sessionID, reason string) uint64 {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = defaultInterruptReason
	}

	interruptRegistry.Lock()
	defer interruptRegistry.Unlock()
	entry := interruptRegistry.entryLocked(sessionID)
	entry.interrupted = true
	entry.reason = reason
	entry.at = time.Now()
	entry.gen++
	return entry.gen
}

// InterruptTurnIfCurrent 置位中断位，**但仅当** gen 仍是当前代编号。
//
// 返回 true 表示落地成功；false 表示期间发生过清除/其它置位 ⇒ 本次落地作废 ✓
// （这是「刚清完又被旧请求置上位」的防线）。
func InterruptTurnIfCurrent(sessionID, reason string, gen uint64) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = defaultInterruptReason
	}

	interruptRegistry.Lock()
	defer interruptRegistry.Unlock()
	entry := interruptRegistry.entryLocked(sessionID)
	if entry.gen != gen {
		// 代编号已变 ⇒ 期间有人清除或置位 ⇒ 这次落地是「旧请求」⇒ 作废 ✓。
		return false
	}
	entry.interrupted = true
	entry.reason = reason
	entry.at = time.Now()
	entry.gen++
	return true
}

// IsInterrupted 查询某会话当前是否处于「已打断」状态。
//
// 推理引擎在关键路径上查询它：已打断 ⇒ 停止继续跑这一回合 ✓。
func IsInterrupted(sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	interruptRegistry.Lock()
	defer interruptRegistry.Unlock()
	entry := interruptRegistry.entries[sessionID]
	return entry != nil && entry.interrupted
}

// InterruptReason 返回某会话的中断原因（未打断时返回空串）。
func InterruptReason(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	interruptRegistry.Lock()
	defer interruptRegistry.Unlock()
	entry := interruptRegistry.entries[sessionID]
	if entry == nil || !entry.interrupted {
		return ""
	}
	return entry.reason
}

// InterruptAt 返回某会话的中断发生时间（未打断时返回零值）。
func InterruptAt(sessionID string) time.Time {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return time.Time{}
	}
	interruptRegistry.Lock()
	defer interruptRegistry.Unlock()
	entry := interruptRegistry.entries[sessionID]
	if entry == nil || !entry.interrupted {
		return time.Time{}
	}
	return entry.at
}

// ClearInterrupt 清除某会话的中断位。
//
// 注意：**清位不影响聊天历史** ✓ —— 打断位与上下文是两回事。
//
// 没有登记项时直接返回，不创建条目：回合收尾每轮都会调用这里，
// 若像旧实现那样 entryLocked 建条目，每个聊过天的会话都会在全局表里
// 留下一条永不回收的记录（内存随会话数无界增长）。
func ClearInterrupt(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	interruptRegistry.Lock()
	defer interruptRegistry.Unlock()
	entry := interruptRegistry.entries[sessionID]
	if entry == nil {
		return
	}
	entry.interrupted = false
	entry.reason = ""
	entry.at = time.Time{}
	// gen +1 ⇒ 此前拿到旧 gen 的「延迟落地」请求全部作废 ✓。
	entry.gen++
}

// CurrentInterruptGen 返回某会话当前的**代编号**（用于 InterruptTurnIfCurrent）。
//
// 尚未登记过的会话代编号为 0（与 entryLocked 新建条目的初值一致），
// 且**不得**在这里创建登记项（理由同 ClearInterrupt）。
func CurrentInterruptGen(sessionID string) uint64 {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0
	}
	interruptRegistry.Lock()
	defer interruptRegistry.Unlock()
	entry := interruptRegistry.entries[sessionID]
	if entry == nil {
		return 0
	}
	return entry.gen
}

// RunIfNotInterrupted 在**同一把锁**下完成「检查 + 状态迁移」。
//
// 对应 Hermes interrupt.py:102-114 的 run_if_not_interrupted：
//   - 会话**未**被打断 ⇒ 调用 fn()，返回 fn 的结果 ✓；
//   - 会话**已**被打断 ⇒ 不调用 fn，直接返回 false ✓。
//
// ⚠️ fn 在锁内执行 ⇒ fn **必须**是短操作，且**不得**回调本文件里的任何函数
// （否则自锁 ⇒ 死锁）。这一点与 Hermes 的实现一致。
func RunIfNotInterrupted(sessionID string, fn func() bool) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	interruptRegistry.Lock()
	defer interruptRegistry.Unlock()
	entry := interruptRegistry.entries[sessionID]
	if entry != nil && entry.interrupted {
		return false
	}
	if fn == nil {
		return true
	}
	return fn()
}

// entryLocked 取（必要时创建）某会话的中断位条目。
//
// 调用方必须已持有 interruptRegistry 的锁 ✓。
func (r *interruptRegistryTable) entryLocked(sessionID string) *interruptEntry {
	entry, ok := r.entries[sessionID]
	if !ok {
		entry = &interruptEntry{}
		r.entries[sessionID] = entry
	}
	return entry
}
