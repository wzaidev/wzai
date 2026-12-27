package statistics

import (
	"testing"
	"time"
)

// TestFloorToHour 覆盖时间桶向下取整到整点。
func TestFloorToHour(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"2026-11-04T10:30:45", "2026-11-04T10:00:00"},
		{"2026-11-04T10:59:59", "2026-11-04T10:00:00"},
		{"2026-11-04T10:00:00", "2026-11-04T10:00:00"},
		{"2026-11-04T00:05:00", "2026-11-04T00:00:00"},
	}
	for _, tt := range tests {
		in, _ := time.Parse("2006-01-02T15:04:05", tt.in)
		want, _ := time.Parse("2006-01-02T15:04:05", tt.want)
		got := FloorToHour(in)
		if !got.Equal(want) {
			t.Errorf("FloorToHour(%s) = %s, want %s", tt.in, got.Format("2006-01-02T15:04:05"), tt.want)
		}
	}
}

// TestBucketAcrossHours 覆盖不同小时桶的区分。
func TestBucketAcrossHours(t *testing.T) {
	t1 := time.Date(2026, 11, 4, 10, 30, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 4, 11, 30, 0, 0, time.UTC)
	b1 := FloorToHour(t1)
	b2 := FloorToHour(t2)
	if b1.Equal(b2) {
		t.Error("不同小时应归入不同桶")
	}
	if !b1.Equal(time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("10:30 的桶应为 10:00: %s", b1)
	}
}

// TestBucketSameHour 覆盖同一小时的桶一致。
func TestBucketSameHour(t *testing.T) {
	t1 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 4, 10, 59, 59, 0, time.UTC)
	if !FloorToHour(t1).Equal(FloorToHour(t2)) {
		t.Error("同一小时应归入相同桶")
	}
}

// TestBucketDayBoundary 覆盖跨天边界。
func TestBucketDayBoundary(t *testing.T) {
	t1 := time.Date(2026, 11, 4, 23, 59, 59, 0, time.UTC)
	t2 := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	b1 := FloorToHour(t1)
	b2 := FloorToHour(t2)
	if b1.Equal(b2) {
		t.Error("跨天应归入不同桶")
	}
	if !b1.Equal(time.Date(2026, 11, 4, 23, 0, 0, 0, time.UTC)) {
		t.Errorf("23:59 的桶应为 23:00: %s", b1)
	}
	if !b2.Equal(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("00:00 的桶应为 00:00: %s", b2)
	}
}
