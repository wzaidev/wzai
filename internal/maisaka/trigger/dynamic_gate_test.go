package trigger

import "testing"

// 测试动态门控的状态管理与阈值判定。对应 Python 的 DynamicReplyGate。

func TestDynamicGate_StaticThreshold_SmallWindow(t *testing.T) {
	gate := NewDynamicReplyGate(3600)
	// 窗口内评分批次不足 MIN_WINDOW_SCORE_COUNT 时，使用静态阈值表。
	gate.RecordProactiveDemand(0.9, 100)
	decision := gate.Evaluate(0.95, 1.0, 200)
	if !decision.ShouldTrigger {
		t.Fatalf("频率=1 时应放行，threshold=%.4f", decision.Threshold)
	}
}

func TestDynamicGate_KeepRatioZero_BlocksAll(t *testing.T) {
	gate := NewDynamicReplyGate(3600)
	gate.RecordProactiveDemand(0.5, 100)
	// frequency=0 -> keepRatio=0 -> threshold=1.0 -> 只有 probability>=1 才放行
	decision := gate.Evaluate(0.8, 0.0, 200)
	if decision.ShouldTrigger {
		t.Fatalf("频率=0 时应拦截，threshold=%.4f", decision.Threshold)
	}
	if decision.Threshold != 1.0 {
		t.Fatalf("keepRatio=0 时阈值应为 1.0，实际 %.4f", decision.Threshold)
	}
}

func TestDynamicGate_FrequencyFull_AlwaysTrigger(t *testing.T) {
	gate := NewDynamicReplyGate(3600)
	gate.RecordProactiveDemand(0.1, 100)
	decision := gate.Evaluate(0.05, 1.0, 200)
	if !decision.ShouldTrigger {
		t.Fatalf("频率=1 时应放行（threshold=0），threshold=%.4f", decision.Threshold)
	}
	if decision.Threshold != 0.0 {
		t.Fatalf("keepRatio=1 时阈值应为 0.0，实际 %.4f", decision.Threshold)
	}
}

func TestDynamicGate_TakeUncountedMessageIDs_Dedup(t *testing.T) {
	gate := NewDynamicReplyGate(3600)
	ids := []string{"a", "b", "a", "c"}
	first := gate.TakeUncountedMessageIDs(ids)
	if len(first) != 3 {
		t.Fatalf("首次应返回 3 个新 ID，实际 %d", len(first))
	}
	second := gate.TakeUncountedMessageIDs(ids)
	if len(second) != 0 {
		t.Fatalf("重复 ID 不应再返回，实际 %d", len(second))
	}
}

func TestDynamicGate_RoundLifecycle(t *testing.T) {
	gate := NewDynamicReplyGate(3600)
	now := 100.0
	gate.RecordProactiveDemand(0.5, now)
	if !gate.IsRoundOpen(now) {
		t.Fatal("记录后应处于开放轮次")
	}
	// 同一轮次内覆盖概率
	gate.RecordProactiveDemand(0.7, now+10)
	if !gate.IsRoundOpen(now + 10) {
		t.Fatal("同一轮次内应保持开放")
	}
	// 关闭轮次
	gate.CloseRound()
	if gate.IsRoundOpen(now + 20) {
		t.Fatal("CloseRound 后应不再开放")
	}
	// 超过 VirtualRoundSeconds 自动结束
	gate.RecordProactiveDemand(0.3, now)                       // CloseRound 后开启新轮次（第 2 条评分）
	gate.RecordProactiveDemand(0.4, now+VirtualRoundSeconds+1) // 超时开启新轮次（第 3 条评分）
	// 原轮次被覆盖，加上两条新轮次，应有 3 条评分记录
	if len(gate.proactiveScores) != 3 {
		t.Fatalf("应有 3 轮评分记录，实际 %d", len(gate.proactiveScores))
	}
}

func TestDynamicGate_ForcedTurn(t *testing.T) {
	gate := NewDynamicReplyGate(3600)
	gate.RecordForcedTurn(100)
	decision := gate.Evaluate(0.0, 1.0, 200)
	// forced expectation 使 expectedTotal > 0，frequency=1 时 threshold=0
	if !decision.ShouldTrigger {
		t.Fatalf("强制触发 + 频率 1 应放行")
	}
	if decision.ExpectedReplies < ForcedTurnExpectedReplies-0.01 {
		t.Fatalf("预计回复应包含强制期望 %.2f，实际 %.2f", ForcedTurnExpectedReplies, decision.ExpectedReplies)
	}
}

func TestDynamicGate_Prune(t *testing.T) {
	gate := NewDynamicReplyGate(100)
	gate.RecordProactiveDemand(0.5, 0)
	gate.RecordReply(10)
	// 窗口外
	gate.Evaluate(0.5, 1.0, 200)
	if len(gate.proactiveScores) != 0 {
		t.Fatalf("窗口外评分应被清理，剩余 %d", len(gate.proactiveScores))
	}
	if len(gate.replyTimes) != 0 {
		t.Fatalf("窗口外回复应被清理，剩余 %d", len(gate.replyTimes))
	}
}
