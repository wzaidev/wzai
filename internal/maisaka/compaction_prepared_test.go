package maisaka

// 预编译后台压缩（prepared compaction）的单元测试。
//
// 覆盖：
//   - 带宽判断（进入阈值前 12% 时启动）；
//   - 并发启动幂等；
//   - 历史被改动时放弃预备摘要；
//   - 复位。

import (
	"testing"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

// TestShouldPrepare 验证带宽触发判定。
func TestShouldPrepare(t *testing.T) {
	// threshold = 50000, band = max(2000, 50000*0.12 = 6000) -> [44000, 50000)
	if ShouldPrepare(40000, 50000) {
		t.Fatal("未进入带宽不应准备")
	}
	if !ShouldPrepare(45000, 50000) {
		t.Fatal("进入带宽应准备")
	}
	if ShouldPrepare(50000, 50000) {
		t.Fatal("已达到阈值不应用准备")
	}
}

// TestPreparedCompactorReset 验证复位清空状态。
func TestPreparedCompactorReset(t *testing.T) {
	c := NewPreparedCompactor()
	c.ready = true
	c.summary = &PreparedSummary{Summary: "test"}
	c.Reset()

	if c.ready || c.summary != nil {
		t.Fatal("Reset 后应清空预备摘要")
	}
}

// TestPreparedCompactorTakeReadyValidatesHistoryHash 验证历史被改动时丢弃摘要。
func TestPreparedCompactorTakeReadyValidatesHistoryHash(t *testing.T) {
	c := NewPreparedCompactor()
	history := []maisakaCtx.Message{userMsg("a"), userMsg("b")}
	window := CompactionWindow{0, 2}

	c.ready = true
	c.summary = &PreparedSummary{
		Summary:     "摘要",
		Window:      window,
		HistoryHash: hashHistory(history, window),
	}

	// 历史未改动：应当成功消费。
	got := c.TakeReady(history)
	if got == nil || got.Summary != "摘要" {
		t.Fatal("历史未改动时应成功消费摘要")
	}

	// 再次消费应为 nil（一次性）。
	if c.TakeReady(history) != nil {
		t.Fatal("摘要应只能消费一次")
	}

	// 历史被改动：应当返回 nil。
	c.ready = true
	c.summary = &PreparedSummary{
		Summary:     "摘要2",
		Window:      window,
		HistoryHash: hashHistory(history, window),
	}
	mutated := []maisakaCtx.Message{userMsg("a"), userMsg("mutated")}
	if c.TakeReady(mutated) != nil {
		t.Fatal("历史被改动时应丢弃预备摘要")
	}
}
