package memoryinject

import (
	"context"
	"strings"
	"testing"
)

func TestCanTrigger_FirstTime(t *testing.T) {
	state := RecallState{}
	cfg := RecallConfig{MinIntervalSeconds: 10, MinNewMessages: 5}
	if !CanTrigger(state, 100, 0, cfg) {
		t.Fatal("首次应可触发")
	}
}

func TestCanTrigger_IntervalNotElapsed(t *testing.T) {
	state := RecallState{LastRecallAt: 100, LastMessageCount: 100}
	cfg := RecallConfig{MinIntervalSeconds: 60, MinNewMessages: 5}
	if CanTrigger(state, 110, 105, cfg) {
		t.Fatal("间隔未到不应触发")
	}
}

func TestCanTrigger_NotEnoughNewMessages(t *testing.T) {
	state := RecallState{LastRecallAt: 100, LastMessageCount: 100}
	cfg := RecallConfig{MinIntervalSeconds: 0, MinNewMessages: 10}
	// totalMessageCount=105, last=100 -> new=5 < 10
	if CanTrigger(state, 105, 200, cfg) {
		t.Fatal("新增消息不足不应触发")
	}
	// totalMessageCount=110, last=100 -> new=10 >= 10
	if !CanTrigger(state, 110, 200, cfg) {
		t.Fatal("新增消息足够应触发")
	}
}

func TestFormatMessageWindow(t *testing.T) {
	msgs := []MessageSnapshot{
		{SenderName: "张三", Text: "你好"},
		{SenderName: "李四", Text: strings.Repeat("x", 300)},
	}
	out := FormatMessageWindow(msgs)
	if !strings.Contains(out, "张三: 你好") {
		t.Fatalf("应包含张三发言，实际 %s", out)
	}
	if !strings.Contains(out, "...") {
		t.Fatal("长文本应被截断")
	}
}

func TestFormatReference(t *testing.T) {
	hits := []string{"记忆1", "记忆2"}
	ref := FormatReference(hits, 1000)
	if !strings.Contains(ref, HeuristicMemoryReferenceMarker) {
		t.Fatal("应包含标记")
	}
	if !strings.Contains(ref, "记忆1") {
		t.Fatal("应包含命中内容")
	}
	if FormatReference(nil, 1000) != "" {
		t.Fatal("空命中应返回空")
	}
}

func TestInjector_DisabledReturnsEmpty(t *testing.T) {
	inj := NewInjector(RecallConfig{Enabled: false}, nil, nil, nil)
	if out := inj.BuildInjection(context.Background(), "s1", "group", "群", "qq", "", "", 100, nil); out != "" {
		t.Fatal("未启用应返回空")
	}
}

func TestInjector_NotEnoughMessages(t *testing.T) {
	inj := NewInjector(RecallConfig{Enabled: true, WindowSize: 100}, nil, nil, nil)
	if out := inj.BuildInjection(context.Background(), "s1", "group", "群", "qq", "", "", 50, nil); out != "" {
		t.Fatal("消息不足应返回空")
	}
}
