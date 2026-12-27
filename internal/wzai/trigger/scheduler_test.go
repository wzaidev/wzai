package trigger

import "testing"

// 测试调度器流水线判定。对应 Python 的 MessageTurnScheduler._evaluate。

func TestScheduler_QuietPeriodDelays(t *testing.T) {
	s := NewScheduler(IdleBackoffConfig{BaseSeconds: 0}, nil)
	result := s.Evaluate(RuntimeSnapshot{
		QuietPeriodRemaining: 0.5,
		PendingMessages:      []PendingMessage{{MessageID: "m1"}},
	})
	if result.Decision != DecisionDelay {
		t.Fatalf("防抖剩余时应 delay，实际 %s", result.Decision)
	}
	if result.DelaySeconds <= 0 {
		t.Fatalf("应返回正延迟，实际 %.2f", result.DelaySeconds)
	}
}

func TestScheduler_WaitStateTriggers(t *testing.T) {
	s := NewScheduler(IdleBackoffConfig{BaseSeconds: 0}, nil)
	result := s.Evaluate(RuntimeSnapshot{
		State:           StateWait,
		PendingMessages: []PendingMessage{{MessageID: "m1"}},
	})
	if result.Decision != DecisionTrigger {
		t.Fatalf("wait 状态收到新消息应 trigger，实际 %s", result.Decision)
	}
}

func TestScheduler_SilentFrequencyTriggers(t *testing.T) {
	s := NewScheduler(IdleBackoffConfig{BaseSeconds: 0}, nil)
	result := s.Evaluate(RuntimeSnapshot{
		State:           StateStop,
		FrequencySilent: true,
		PendingMessages: []PendingMessage{{MessageID: "m1"}},
	})
	if result.Decision != DecisionTrigger {
		t.Fatalf("静默消费应 trigger，实际 %s", result.Decision)
	}
}

func TestScheduler_ForcedTurnTriggers(t *testing.T) {
	s := NewScheduler(IdleBackoffConfig{BaseSeconds: 0}, nil)
	result := s.Evaluate(RuntimeSnapshot{
		State:           StateStop,
		ForcedTurn:      true,
		PendingMessages: []PendingMessage{{MessageID: "m1", UserID: "u1"}},
	})
	if result.Decision != DecisionTrigger {
		t.Fatalf("强制触发应 trigger，实际 %s", result.Decision)
	}
}

func TestScheduler_PrivateChatAlwaysTriggers(t *testing.T) {
	s := NewScheduler(IdleBackoffConfig{BaseSeconds: 0}, nil)
	result := s.Evaluate(RuntimeSnapshot{
		State:           StateStop,
		IsGroupSession:  false,
		PendingMessages: []PendingMessage{{MessageID: "m1", UserID: "u1"}},
	})
	if result.Decision != DecisionTrigger {
		t.Fatalf("私聊不设动态门控应 trigger，实际 %s", result.Decision)
	}
}

func TestScheduler_EmptyExternalWaits(t *testing.T) {
	s := NewScheduler(IdleBackoffConfig{BaseSeconds: 0}, nil)
	result := s.Evaluate(RuntimeSnapshot{
		State:           StateStop,
		IsGroupSession:  true,
		PendingMessages: []PendingMessage{{MessageID: "m1", IsNotify: true}}, // 全是 notify
	})
	if result.Decision != DecisionWait {
		t.Fatalf("没有外部消息应 wait，实际 %s", result.Decision)
	}
}
