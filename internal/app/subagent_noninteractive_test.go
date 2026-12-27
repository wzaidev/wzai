package app

// 本文件钉住「子代理的命令审批是**非交互**的」。
//
// 背景：子代理执行器调的是 `approver.ApproveCommand` ✓，
// 而它**会等人工决议**（`internal/authz/approval.go` 的 `Wait` ✓）⇒
// 三个子代理槽位可以被「**等着审批**」占满 ✗ ⇒ 子代理从此卡住 ✗。
// Hermes 的做法：给子进程装**非交互审批回调 + 默认拒绝**
// （`tools/delegate_tool_config.py:37-43` ✓）。
//
// ⇒ 这里照此办理 ✓：**只有安全命令自动放行** ✓，其余**一律拒绝** ✓（失败关闭 ✓）。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/maibot/maibot/internal/authz"
)

// TestSubagentCommandApprovalIsNonInteractive 验证：
// 需要审批的命令 ⇒ **立刻拒绝** ✓（不等人工 ✓）且理由说清 ✓。
func TestSubagentCommandApprovalIsNonInteractive(t *testing.T) {
	approver := subagentNonInteractiveApprover{}

	start := time.Now()
	d := approver.ApproveCommand(context.Background(), "s", "run_command", "rm -rf /", "")
	elapsed := time.Since(start)

	assert.False(t, d.Approved, "危险命令必须被拒绝")
	assert.Equal(t, "subagent_non_interactive", d.Source)
	assert.Contains(t, d.Reason, "不能等待人工审批",
		"理由要说清是「不能等」而不是「被人工拒绝」")
	assert.Less(t, elapsed, 200*time.Millisecond,
		"子代理的审批必须**立刻**返回（否则会占住子代理槽位）")
}

// TestSubagentSafeCommandIsAllowed 验证：
// 安全命令**照常放行** ✓ —— 非交互不等于把闸门关死 ✓。
func TestSubagentSafeCommandIsAllowed(t *testing.T) {
	approver := subagentNonInteractiveApprover{}

	d := approver.ApproveCommand(context.Background(), "s", "run_command", "echo hello", "")
	assert.True(t, d.Approved, "安全命令应当自动放行：%+v", d)
	assert.Equal(t, "subagent_auto_safe", d.Source)

	// 显式要求人工审批的命令 ⇒ 仍然拒绝 ✓（失败关闭 ✓）。
	d = approver.ApproveCommand(context.Background(), "s", "run_command", "sudo systemctl restart nginx", "")
	assert.False(t, d.Approved, "需要审批的命令必须拒绝（子代理不等人工）")
	assert.Equal(t, authz.Decision{}.Approved, false)
}
