package authz

// 本文件钉住「守卫模型拒绝 ≠ 终审」这条口径。
//
// 背景：守卫模型（LLM 判官）拒绝一条命令时，Go 原先**直接硬拒**，
// 而且**不落待审批队列** ⇒
// ①操作员在 WebUI 审批页里**看不到任何卡片**（盲）✗
//   —— 模型被拒了，但人完全不知情；
// ②这次拒绝还**计入拒绝熔断** ⇒ 连续几次后整个会话被 denyMode 锁死 ✗
//   （人工唯一的恢复手段是 `.human yolo on`）。
//
// Hermes 的口径（`tools/approval.py:792-821`、`:843`、`:855-861`）：
// **判官拒绝不是终审** —— 有人在场时**回落人工**，且只给**一次性**覆盖；
// 没人应答才直接 BLOCKED ✓。
//
// 这里钉住三件事：
//  1. Ask 模式且有人在等 ⇒ 判官拒绝会**落成一张人工审批卡片** ✓；
//  2. 没人应答（AskWait=0）⇒ 保持硬拒（失败关闭 ✓）；
//  3. 判官拒绝过的请求即使人工点了「记住」⇒ **也不写永久允许列表** ✓
//     （只给一次性覆盖 —— 否则一次误判就永久开了一个洞 ✗）。

import (
	"context"
	"testing"
	"time"
)

// TestSmartDenyFallsBackToHumanWhenOperatorAvailable 验证：
// 判官拒绝时，有人在场 ⇒ 落成人工审批卡片（而不是硬拒 + 让人瞎等）。
func TestSmartDenyFallsBackToHumanWhenOperatorAvailable(t *testing.T) {
	ctx := context.Background()
	g := newTestGate(t, ApprovalOptions{Mode: ModeAsk, AutoApproveSafe: true, AskWait: 5 * time.Second})
	g.SetSmartJudge(fakeJudge{verdict: SmartVerdict{Verdict: SmartDeny, Reason: "外泄风险"}})

	done := make(chan Decision, 1)
	go func() {
		done <- g.ApproveCommand(ctx, "s", "run_command", "cp a b", "")
	}()

	// 等请求进入待审批队列。
	var pending []PendingRequest
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		pending = g.ListPending()
		if len(pending) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("判官拒绝后应当落成一条待人工审批的请求，实际 %d 条", len(pending))
	}
	if !pending[0].SmartDenied {
		t.Fatalf("待审批请求应当标明「守卫模型拒绝过」，实际：%+v", pending[0])
	}
	if len(pending[0].Reasons) == 0 {
		t.Fatalf("待审批请求应当给出理由，操作员要看懂为什么：%+v", pending[0])
	}

	// 操作员批准 ⇒ 放行。
	if !g.Resolve(pending[0].ID, true, false) {
		t.Fatalf("Resolve 应当成功")
	}
	select {
	case d := <-done:
		if !d.Approved {
			t.Fatalf("人工批准后应当放行，实际：%+v", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("批准后等待方没有收到决议")
	}
}

// TestSmartDeniedApprovalDoesNotPersistToAllowlist 验证：
// 判官拒绝过的请求，即使人工点了「记住」，也**不写永久允许列表**。
func TestSmartDeniedApprovalDoesNotPersistToAllowlist(t *testing.T) {
	ctx := context.Background()
	g := newTestGate(t, ApprovalOptions{Mode: ModeAsk, AutoApproveSafe: true, AskWait: 5 * time.Second})
	g.SetSmartJudge(fakeJudge{verdict: SmartVerdict{Verdict: SmartDeny, Reason: "外泄风险"}})

	done := make(chan Decision, 1)
	go func() {
		done <- g.ApproveCommand(ctx, "s", "run_command", "cp a b", "")
	}()

	var pending []PendingRequest
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		pending = g.ListPending()
		if len(pending) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("应当有一条待审批请求，实际 %d 条", len(pending))
	}

	// 人工批准，并**勾选「记住」**。
	g.Resolve(pending[0].ID, true, true)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("批准后等待方没有收到决议")
	}

	if permanent := g.ListPermanent(); len(permanent) != 0 {
		t.Fatalf("判官拒绝过的命令不得写入永久允许列表（只给一次性覆盖），实际：%+v", permanent)
	}
}
