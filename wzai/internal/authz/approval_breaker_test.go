package authz

// 审批门的**拒绝计数**回归测试。
//
// 背景：同一次人工拒绝会被**观察到两次**——
//
//	操作员 Resolve(拒绝) → 等待方从 channel 收到拒绝 → 等待方也记一次
//
// 两个事件说的是同一次拒绝。早期实现两个地方都记，
// 于是配置里 breaker_threshold = 3 实际会在 **2 次**人工拒绝后触发，
// 熔断比运维预期早一半（实测：第 2 次拒绝后 count=4、tripped=true）。
//
// 本文件钉住「一次拒绝 = 一次计数」。

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// newBreakerTestGate 建一个带熔断配置的审批门。
func newBreakerTestGate(t *testing.T, threshold int) *Gate {
	t.Helper()
	return NewGateAtPath(ApprovalOptions{
		Mode:             ModeAsk,
		AutoApproveSafe:  true,
		AskWait:          5 * time.Second,
		BreakerThreshold: threshold,
		BreakerCooldown:  time.Minute,
	}, nil, filepath.Join(t.TempDir(), "approval_state.json"))
}

// denyOnce 走一次完整的「人工拒绝」流程：
// 提交请求 → 操作员拒绝 → 等待方收到拒绝结果。
func denyOnce(t *testing.T, g *Gate, session, command string) {
	t.Helper()
	go func() {
		// 等请求进入待审批队列后再拒绝。
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			pending := g.ListPending()
			if len(pending) > 0 {
				g.Resolve(pending[0].ID, false, false)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	_ = g.ApproveCommand(context.Background(), session, "run_command", command, "")
}

// TestOneHumanDenialCountsOnce 验证一次人工拒绝只计一次连续拒绝。
//
// 回归点：Resolve 里记一次、等待方收到拒绝又记一次 → count=2。
// 修复后 count 必须是 1。
func TestOneHumanDenialCountsOnce(t *testing.T) {
	g := newBreakerTestGate(t, 3)

	denyOnce(t, g, "s1", "cp a b")

	count, tripped, _ := g.DenialState("s1")
	if count != 1 {
		t.Fatalf("一次人工拒绝应计 1 次，实际计了 %d 次（重复计数）", count)
	}
	if tripped {
		t.Fatal("一次拒绝不应触发熔断（阈值=3）")
	}
}

// TestBreakerTripsOnThirdDenialNotSecond 验证熔断在第 3 次拒绝后触发。
//
// 回归点：早期实现第 2 次拒绝后 count 就到了 4，熔断提前触发。
// 修复后必须到第 3 次才熔断 —— 这正是配置里 breaker_threshold=3 的含义。
func TestBreakerTripsOnThirdDenialNotSecond(t *testing.T) {
	g := newBreakerTestGate(t, 3)

	denyOnce(t, g, "s2", "cp c1 c2")
	if _, tripped, _ := g.DenialState("s2"); tripped {
		t.Fatal("第 1 次拒绝后不应熔断")
	}

	denyOnce(t, g, "s2", "cp c3 c4")
	count, tripped, _ := g.DenialState("s2")
	if tripped {
		t.Fatalf("第 2 次拒绝后不应熔断（阈值=3），实际 count=%d 已熔断", count)
	}
	if count != 2 {
		t.Fatalf("第 2 次拒绝后计数应为 2，实际 %d", count)
	}

	denyOnce(t, g, "s2", "cp c5 c6")
	count, tripped, reason := g.DenialState("s2")
	if !tripped {
		t.Fatalf("第 3 次拒绝后应触发熔断，实际 count=%d tripped=%v", count, tripped)
	}
	if reason == "" {
		t.Fatal("熔断应带原因")
	}
}

// TestApprovalResetsDenialCount 验证一次批准清空连续拒绝计数。
func TestApprovalResetsDenialCount(t *testing.T) {
	g := newBreakerTestGate(t, 3)

	denyOnce(t, g, "s3", "cp a b")
	denyOnce(t, g, "s3", "cp c d")
	if count, _, _ := g.DenialState("s3"); count != 2 {
		t.Fatalf("2 次拒绝后计数应为 2，实际 %d", count)
	}

	// 一次人工批准应把计数清零。
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			pending := g.ListPending()
			if len(pending) > 0 {
				g.Resolve(pending[0].ID, true, false)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	_ = g.ApproveCommand(context.Background(), "s3", "run_command", "cp e f", "")

	if count, tripped, _ := g.DenialState("s3"); count != 0 || tripped {
		t.Fatalf("批准后计数应清零，实际 count=%d tripped=%v", count, tripped)
	}
}
