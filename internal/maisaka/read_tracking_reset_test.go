package maisaka

// 本文件钉住「上下文压缩 ⇒ 重置沙盒读去重」的**接线**。
//
// 为什么其中一条用**源码扫描**当护栏 ✓：
// 运行时那条路径要拉起模型（一次完整压缩 ⇒ 一次模型调用 ⇒ 很重 ✗），
// 而这里要钉的性质恰恰是「**两个「历史被替换」的调用点都调了它**」✓ ——
// 那是一个**调用点**的性质 ⇒ 扫描是最诚实的钉法 ✓
//（与 `internal/app/computer_singleton_test.go` 同一思路 ✓ —— 接线层的 bug 用接线层的护栏 ✓）。
//
// 而**行为**那一半在 `internal/computer/readtrack_reset_test.go` ✓：
// 「重置之后重新给全文」✓ —— 两边合起来才完整 ✓。

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResetReadTrackingInvokesInjectedCallback 验证：
// 注入的回调会被调用 ✓；没注入时**不会 panic** ✓。
func TestResetReadTrackingInvokesInjectedCallback(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s-read-tracking"})

	// 没注入回调 ⇒ 不 panic ✓（没有沙盒 / 不启用读去重时 ✓）。
	assert.NotPanics(t, rt.resetReadTracking, "没有注入回调时不应 panic")

	called := 0
	rt.SetReadTrackingReset(func() { called++ })
	rt.resetReadTracking()
	assert.Equal(t, 1, called, "注入的回调应当被调用一次")

	rt.resetReadTracking()
	assert.Equal(t, 2, called, "每压缩一次就应当调一次")
}

// TestCompactionPathsResetReadTracking 验证：
// 压缩的**两个**「历史被替换」调用点都调了 `resetReadTracking()` ✓ ——
// 漏掉任一个 ⇒ 走那条路径压缩后，模型会去引用**已经看不到**的内容 ✗。
func TestCompactionPathsResetReadTracking(t *testing.T) {
	raw, err := os.ReadFile("compaction.go")
	require.NoError(t, err, "读不到 compaction.go")
	src := string(raw)

	assert.Contains(t, src, "rt.resetReadTracking()",
		"压缩路径必须重置读去重记账")

	// ⚠️ **必须先把注释行剔掉再数** ✓ ——
	// 这个坑是真踩过的：反向验证时把调用**注释掉**，
	// 测试**居然还绿** ✗ ⇒ 说明「扫源码」这个护栏本身**必须先证明它能抓住** ✓。
	// ⇒ 只数**真正的代码行** ✓（行首是 `//` 的一律不算 ✓）。
	codeLines := 0
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		codeLines += strings.Count(line, "rt.resetReadTracking()")
	}
	assert.Equal(t, 2, codeLines,
		"两处「历史被替换」的路径都必须重置（后台预备摘要 + 现场压缩）")
}
