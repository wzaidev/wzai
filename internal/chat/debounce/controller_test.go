package debounce

import (
	"context"
	"testing"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

func TestNormalizeMode(t *testing.T) {
	cases := []struct {
		input string
		want  DebounceMode
	}{
		{"off", ModeOff},
		{"fast", ModeFast},
		{"natural", ModeNatural},
		{"steady", ModeSteady},
		{"", ModeNatural},
		{"invalid", ModeNatural},
		{"FAST", ModeFast},
	}
	for _, c := range cases {
		if got := NormalizeMode(c.input); got != c.want {
			t.Fatalf("NormalizeMode(%q) = %v, want %v", c.input, got, c.want)
		}
	}
}

func TestMessageDebouncer_QuietOpenBatch(t *testing.T) {
	d := NewMessageDebouncer()
	reason := d.Observe(ObserveInput{
		Author:      "user1",
		IsBareImage: false,
		IsPureEmoji: false,
		AtBot:       false,
		ReceivedAt:  100,
		WallTime:    100,
		Now:         100,
		Mode:        ModeNatural,
	})
	if reason == "" {
		t.Fatal("应返回非空规则说明")
	}
	// 安静开批（无上一条消息），natural 档等待 2 秒。
	deadline, ok := d.Deadline()
	if !ok {
		t.Fatal("应设置截止时间")
	}
	if deadline != 102 {
		t.Fatalf("安静开批截止时间应为 102, 实际 %v", deadline)
	}
}

func TestMessageDebouncer_ActiveOpenBatch(t *testing.T) {
	d := NewMessageDebouncer()
	// 第一条消息建立上一条记录。
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeNatural,
	})
	d.Consume()

	// 第二条消息在 5 秒后到达，应按活跃开批（<= 30 秒）。
	reason := d.Observe(ObserveInput{
		Author: "user2", ReceivedAt: 105, WallTime: 105, Now: 105, Mode: ModeNatural,
	})
	deadline, _ := d.Deadline()
	// 活跃开批 natural 档等待 5 秒：105 + 5 = 110。
	if deadline != 110 {
		t.Fatalf("活跃开批截止时间应为 110, 实际 %v (reason=%s)", deadline, reason)
	}
}

func TestMessageDebouncer_SameAuthorContinue(t *testing.T) {
	d := NewMessageDebouncer()
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeNatural,
	})
	// 同人续发。
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 101, WallTime: 101, Now: 101, Mode: ModeNatural,
	})
	deadline, _ := d.Deadline()
	// 同人续发 natural 档 2 秒：101 + 2 = 103。
	if deadline != 103 {
		t.Fatalf("同人续发截止时间应为 103, 实际 %v", deadline)
	}
}

func TestMessageDebouncer_DifferentAuthor(t *testing.T) {
	d := NewMessageDebouncer()
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeNatural,
	})
	d.Observe(ObserveInput{
		Author: "user2", ReceivedAt: 101, WallTime: 101, Now: 101, Mode: ModeNatural,
	})
	deadline, _ := d.Deadline()
	// 换人 natural 档 0.5 秒：101 + 0.5 = 101.5。
	if deadline != 101.5 {
		t.Fatalf("换人截止时间应为 101.5, 实际 %v", deadline)
	}
}

func TestMessageDebouncer_BatchLimit(t *testing.T) {
	d := NewMessageDebouncer()
	// 第一条消息在 t=100，steady 安静开批 4 秒，deadline=104。
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeSteady,
	})
	// 第二条消息在 t=103（仍在 deadline=104 之前）。
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 103, WallTime: 103, Now: 103, Mode: ModeSteady,
	})
	deadline, _ := d.Deadline()
	// steady 同人续发 4 秒：103 + 4 = 107，但整批上限 100 + 8 = 108。
	// deadline = min(107, 108) = 107。
	if deadline != 107 {
		t.Fatalf("整批上限应为 107, 实际 %v", deadline)
	}
}

func TestMessageDebouncer_MentionLimit(t *testing.T) {
	d := NewMessageDebouncer()
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeSteady,
	})
	// @ bot：截止时间不得晚于收到后 1 秒。
	d.Observe(ObserveInput{
		Author: "user2", ReceivedAt: 101, WallTime: 101, Now: 101, Mode: ModeSteady, AtBot: true,
	})
	deadline, _ := d.Deadline()
	// @ 上限：101 + 1 = 102。
	if deadline != 102 {
		t.Fatalf("@ 上限应为 102, 实际 %v", deadline)
	}
}

func TestMessageDebouncer_BareImageMinWait(t *testing.T) {
	d := NewMessageDebouncer()
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeFast,
	})
	d.Consume()
	// 裸图开批：fast 安静开批 1 秒，但裸图至少 4 秒。
	d.Observe(ObserveInput{
		Author: "user2", IsBareImage: true, ReceivedAt: 105, WallTime: 105, Now: 105, Mode: ModeFast,
	})
	deadline, _ := d.Deadline()
	// 活跃开批（5 - 100 = 5 <= 30），fast 活跃 3 秒，但裸图至少 4 秒：105 + 4 = 109。
	if deadline != 109 {
		t.Fatalf("裸图开批至少 4 秒，截止时间应为 109, 实际 %v", deadline)
	}
}

func TestMessageDebouncer_PureEmojiNoExtend(t *testing.T) {
	d := NewMessageDebouncer()
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeNatural,
	})
	// 第一条非表情包消息后，截止时间为 102。
	firstDeadline, _ := d.Deadline()
	// 纯表情包不能延长等待。
	d.Observe(ObserveInput{
		Author: "user1", IsPureEmoji: true, ReceivedAt: 101, WallTime: 101, Now: 101, Mode: ModeNatural,
	})
	secondDeadline, _ := d.Deadline()
	if secondDeadline > firstDeadline {
		t.Fatalf("纯表情包不应延长等待: %v > %v", secondDeadline, firstDeadline)
	}
}

func TestMessageDebouncer_OffMode(t *testing.T) {
	d := NewMessageDebouncer()
	reason := d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeOff,
	})
	if _, ok := d.Deadline(); ok {
		t.Fatal("off 模式不应设置截止时间")
	}
	if reason == "" {
		t.Fatal("应返回规则说明")
	}
}

func TestMessageDebouncer_ExpiredBatchNotExtended(t *testing.T) {
	d := NewMessageDebouncer()
	// natural 安静开批 2 秒，deadline=102。
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeNatural,
	})
	// 在 deadline 已过之后（t=200 >> 102）收到新消息。
	d.Observe(ObserveInput{
		Author: "user2", ReceivedAt: 200, WallTime: 200, Now: 200, Mode: ModeNatural,
	})
	deadline, _ := d.Deadline()
	// 批次已到期（102 < 200），新消息不延长原批次，但仍进入 else 分支：
	// "批次已到期，不再延长等待"，deadline 保持为 102。
	if deadline != 102 {
		t.Fatalf("已到期批次不应被延长: deadline=%v (应为 102)", deadline)
	}
}

func TestMessageDebouncer_Consume(t *testing.T) {
	d := NewMessageDebouncer()
	d.Observe(ObserveInput{
		Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeNatural,
	})
	d.Consume()
	if _, ok := d.Deadline(); ok {
		t.Fatal("Consume 后应清除截止时间")
	}
}

func TestMessageDebouncer_Wait(t *testing.T) {
	d := NewMessageDebouncer()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	// 在另一个 goroutine 中触发变化。
	go func() {
		time.Sleep(10 * time.Millisecond)
		d.Observe(ObserveInput{
			Author: "user1", ReceivedAt: 100, WallTime: 100, Now: 100, Mode: ModeNatural,
		})
	}()

	if !d.Wait(ctx) {
		t.Fatal("Wait 应在状态变化时返回 true")
	}
}

func TestMessageDebouncer_WaitTimeout(t *testing.T) {
	d := NewMessageDebouncer()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if d.Wait(ctx) {
		t.Fatal("超时时应返回 false")
	}
}

func TestGetMessageShape_Text(t *testing.T) {
	msg := buildTestMessage([]string{"text"}, "你好")
	kind, textLen := GetMessageShape(msg)
	if kind != ShapeText || textLen != 2 {
		t.Fatalf("纯文本应为 kind=0 len=2, 实际 kind=%d len=%d", kind, textLen)
	}
}

func TestGetMessageShape_Image(t *testing.T) {
	msg := buildTestMessage([]string{"image"}, "")
	kind, _ := GetMessageShape(msg)
	if kind != ShapeImage {
		t.Fatalf("图片应为 kind=1, 实际 %d", kind)
	}
}

func TestGetMessageShape_Emoji(t *testing.T) {
	msg := buildTestMessage([]string{"emoji"}, "")
	kind, _ := GetMessageShape(msg)
	if kind != ShapeEmoji {
		t.Fatalf("表情包应为 kind=2, 实际 %d", kind)
	}
}

func TestIsPureEmoji(t *testing.T) {
	msg := buildTestMessage([]string{"emoji"}, "")
	if !IsPureEmoji(msg) {
		t.Fatal("无文字的表情包应为纯表情包")
	}
}

func TestIsBareImage(t *testing.T) {
	msg := buildTestMessage([]string{"image"}, "")
	if !IsBareImage(msg) {
		t.Fatal("无文字的图片应为裸图")
	}
	// 有文字的图片不应为裸图。
	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.TextComponent{Text: "看这张图"})
	seq.Add(&datamodel.ImageComponent{})
	msgWithText := &datamodel.SessionMessage{RawMessage: seq}
	if IsBareImage(msgWithText) {
		t.Fatal("有文字的图片不应为裸图")
	}
}
