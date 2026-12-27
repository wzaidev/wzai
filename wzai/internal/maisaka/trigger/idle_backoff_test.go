package trigger

import "testing"

// 测试空闲退避控制器的指数退避与重置逻辑。对应 Python 的 IdleBackoffController。

func TestIdleBackoff_NoBackoffBeforeStartCount(t *testing.T) {
	now := 1000.0
	b := NewIdleBackoffController(IdleBackoffConfig{
		BaseSeconds:        30,
		CapSeconds:         300,
		StartCount:         2,
		BypassPendingCount: 3,
	}, func() float64 { return now })

	// 第一次空闲：count < startCount，不退避
	b.RecordCycleResult("planner_no_tool_end", true, true, false)
	if d := b.GetDelaySeconds(1, true, false); d != 0 {
		t.Fatalf("count=1 < startCount=2 应不退避，实际 %.2f", d)
	}
	// 第二次空闲：count == startCount，开始退避
	b.RecordCycleResult("planner_no_tool_end", true, true, false)
	d := b.GetDelaySeconds(1, true, false)
	if d <= 0 {
		t.Fatalf("count=2 >= startCount=2 应退避，实际 %.2f", d)
	}
	// 指数退避：base * 2^0 = base
	if d < 29 || d > 31 {
		t.Fatalf("首次退避应为 base=30，实际 %.2f", d)
	}
}

func TestIdleBackoff_ExponentialGrowth(t *testing.T) {
	now := 1000.0
	b := NewIdleBackoffController(IdleBackoffConfig{
		BaseSeconds: 10,
		CapSeconds:  1000,
		StartCount:  1,
	}, func() float64 { return now })

	b.RecordCycleResult("planner_no_tool_end", true, true, false) // count=1, exponent=0, 10*2^0=10
	now += b.GetDelaySeconds(1, true, false)
	b.RecordCycleResult("planner_no_tool_end", true, true, false) // count=2, exponent=1, 10*2^1=20
	d2 := b.GetDelaySeconds(1, true, false)
	if d2 < 19 || d2 > 21 {
		t.Fatalf("第二次退避应为 20，实际 %.2f", d2)
	}
}

func TestIdleBackoff_CappedByCapSeconds(t *testing.T) {
	now := 1000.0
	b := NewIdleBackoffController(IdleBackoffConfig{
		BaseSeconds: 100,
		CapSeconds:  150,
		StartCount:  1,
	}, func() float64 { return now })

	b.RecordCycleResult("planner_no_tool_end", true, true, false) // 100*2^0=100
	now += b.GetDelaySeconds(1, true, false)
	b.RecordCycleResult("planner_no_tool_end", true, true, false) // 100*2^1=200 -> capped 150
	d := b.GetDelaySeconds(1, true, false)
	if d > 151 || d < 149 {
		t.Fatalf("应被 cap=150 限制，实际 %.2f", d)
	}
}

func TestIdleBackoff_ResetsOnNonIdle(t *testing.T) {
	now := 1000.0
	b := NewIdleBackoffController(IdleBackoffConfig{
		BaseSeconds: 30, CapSeconds: 300, StartCount: 1,
	}, func() float64 { return now })

	b.RecordCycleResult("planner_no_tool_end", true, true, false)
	b.RecordCycleResult("reply", false, true, false) // 非空闲原因应重置
	if b.Count() != 0 {
		t.Fatalf("非空闲原因应重置计数，实际 %d", b.Count())
	}
	if d := b.GetDelaySeconds(1, true, false); d != 0 {
		t.Fatalf("重置后不应退避，实际 %.2f", d)
	}
}

func TestIdleBackoff_PrivateChatNoBackoff(t *testing.T) {
	now := 1000.0
	b := NewIdleBackoffController(IdleBackoffConfig{
		BaseSeconds: 30, CapSeconds: 300, StartCount: 1,
	}, func() float64 { return now })
	b.RecordCycleResult("planner_no_tool_end", true, true, false)
	if d := b.GetDelaySeconds(1, false, false); d != 0 {
		t.Fatalf("私聊不应退避，实际 %.2f", d)
	}
}

func TestIdleBackoff_FocusActiveResets(t *testing.T) {
	now := 1000.0
	b := NewIdleBackoffController(IdleBackoffConfig{
		BaseSeconds: 30, CapSeconds: 300, StartCount: 1,
	}, func() float64 { return now })
	b.RecordCycleResult("planner_no_tool_end", true, true, false)
	if d := b.GetDelaySeconds(1, true, true); d != 0 {
		t.Fatalf("专注模式激活时应重置，实际 %.2f", d)
	}
	if b.Count() != 0 {
		t.Fatalf("专注模式激活应重置计数，实际 %d", b.Count())
	}
}

func TestIdleBackoff_BypassByPendingCount(t *testing.T) {
	now := 1000.0
	b := NewIdleBackoffController(IdleBackoffConfig{
		BaseSeconds: 30, CapSeconds: 300, StartCount: 1, BypassPendingCount: 3,
	}, func() float64 { return now })
	b.RecordCycleResult("planner_no_tool_end", true, true, false)
	if d := b.GetDelaySeconds(3, true, false); d != 0 {
		t.Fatalf("待处理数 >= bypass 阈值应绕过退避，实际 %.2f", d)
	}
}
