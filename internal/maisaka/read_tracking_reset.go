package maisaka

// 本文件提供「上下文压缩后重置沙盒读去重」的接线口。
//
// 背景：沙盒的 `read_file` 有**读去重** ✓ —— 同一个文件没变时，
// 第二次读只回一句「先前已读过它」的摘要 ✓（省 token ✓）。
// 但**上下文压缩**会把先前读到的**正文**从上下文里挤掉 ✓ ⇒
// 之后若还回摘要 ⇒ 模型会去引用**它已经看不到**的内容 ✗✗。
//
// ⇒ 所以压缩**真的替换了历史**之后，必须重置一次记账 ✓
// （Hermes 的 `reset_file_dedup` ✓ —— 见 `tools/file_tools_read_tracking.py` ✓）。
//
// ⚠️ **调用时机很关键** ✓：只能在**历史被替换之后**调 ✓ ——
// `compactHistoryIfNeeded` **每轮都跑** ✓ ⇒ 在入口重置会让去重**永远不生效** ✗。

// SetReadTrackingReset 注入「上下文压缩后重置读去重记账」的回调。
//
// nil = 不重置 ✓（没有沙盒 / 不启用读去重时 ✓）。
func (rt *Runtime) SetReadTrackingReset(reset func()) {
	rt.mu.Lock()
	rt.readTrackingReset = reset
	rt.mu.Unlock()
}

// resetReadTracking 在上下文压缩后重置沙盒的「读去重」记账。
func (rt *Runtime) resetReadTracking() {
	rt.mu.RLock()
	reset := rt.readTrackingReset
	rt.mu.RUnlock()
	if reset != nil {
		reset()
	}
}
