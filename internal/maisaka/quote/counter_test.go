package quote

import (
	"testing"
	"time"
)

// 测试引用计数器。对应 Python 的 ReplyQuoteCounter。

func TestCounter_RecordAndSnapshot(t *testing.T) {
	c := NewCounter("s1")
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	received := now

	c.Record("m1", "u1", now, &received, false)
	c.Record("m2", "u1", now.Add(5*time.Second), nil, false)
	c.Record("m3", "u2", now.Add(10*time.Second), nil, false)

	ctx := c.Snapshot("m1", &now)
	if ctx == nil {
		t.Fatal("m1 应有快照")
	}
	if ctx.TargetDistance == nil {
		t.Fatal("m1 距离应在窗口内")
	}
	if *ctx.TargetDistance != 2 {
		t.Fatalf("m1 距离应为 2（m3 是第 3 条，m1 是第 1 条），实际 %d", *ctx.TargetDistance)
	}
	if ctx.PreviousSenderID != "u2" {
		t.Fatalf("上一发送者应为 u2，实际 %s", ctx.PreviousSenderID)
	}
	if ctx.PreviousBurst != 1 {
		t.Fatalf("u2 首条发言 burst 应为 1，实际 %d", ctx.PreviousBurst)
	}
}

func TestCounter_RecordDedup(t *testing.T) {
	c := NewCounter("s1")
	now := time.Now()
	c.Record("m1", "u1", now, nil, false)
	c.Record("m1", "u1", now, nil, false) // 重复
	if c.Snapshot("m1", &now) == nil {
		t.Fatal("m1 应已记录")
	}
	// sequence 应仍为 1
	ctx := c.Snapshot("m1", &now)
	if ctx.TargetDistance == nil || *ctx.TargetDistance != 0 {
		t.Fatalf("重复记录不应增加序号，距离应为 0")
	}
}

func TestCounter_BurstTracking(t *testing.T) {
	c := NewCounter("s1")
	now := time.Now()
	for i := 0; i < 5; i++ {
		c.Record("m"+itoa(i), "u1", now.Add(time.Duration(i)*time.Second), nil, false)
	}
	ctx := c.Snapshot("m0", &now)
	if ctx.PreviousBurst != 5 {
		t.Fatalf("连续 5 条同一发送者 burst 应为 5，实际 %d", ctx.PreviousBurst)
	}
}

func TestCounter_BurstCappedAt16(t *testing.T) {
	c := NewCounter("s1")
	now := time.Now()
	for i := 0; i < 20; i++ {
		c.Record("m"+itoa(i), "u1", now.Add(time.Duration(i)*time.Second), nil, false)
	}
	ctx := c.Snapshot("m0", &now)
	if ctx.PreviousBurst != 16 {
		t.Fatalf("burst 应被限制在 16，实际 %d", ctx.PreviousBurst)
	}
}

func TestCounter_SnapshotUnrecordedReturnsNil(t *testing.T) {
	c := NewCounter("s1")
	if c.Snapshot("unknown", nil) != nil {
		t.Fatal("未记录的消息应返回 nil")
	}
}

func TestCounter_NotifySkipped(t *testing.T) {
	c := NewCounter("s1")
	now := time.Now()
	c.Record("m1", "u1", now, nil, true) // notify 不记录
	if c.Snapshot("m1", &now) != nil {
		t.Fatal("notify 消息不应被记录")
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	digits := [20]byte{}
	pos := len(digits)
	for i > 0 {
		pos--
		digits[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(digits[pos:])
}
