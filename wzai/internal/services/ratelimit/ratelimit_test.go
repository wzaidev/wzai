package ratelimit

import (
	"context"
	"testing"
	"time"
)

// TestLimiterAllow 覆盖令牌桶允许/拒绝。
func TestLimiterAllow(t *testing.T) {
	lim := NewLimiter(3, 1) // 容量3，每秒补1
	// 前三次应该允许。
	for i := 0; i < 3; i++ {
		if !lim.Allow() {
			t.Fatalf("第 %d 次应允许", i+1)
		}
	}
	// 第四次应拒绝。
	if lim.Allow() {
		t.Fatal("第四次应拒绝")
	}
}

// TestLimiterRefill 覆盖令牌补充。
func TestLimiterRefill(t *testing.T) {
	lim := NewLimiter(2, 100) // 容量2，每秒补100（即10ms补1）
	lim.Allow()
	lim.Allow()
	// 等待补充。
	time.Sleep(30 * time.Millisecond)
	if !lim.Allow() {
		t.Fatal("等待后应补充令牌")
	}
}

// TestLimiterWait 覆盖阻塞等待。
func TestLimiterWait(t *testing.T) {
	lim := NewLimiter(1, 100) // 容量1，每秒补100
	if err := lim.Wait(context.Background()); err != nil {
		t.Fatalf("第一次 Wait 失败: %v", err)
	}
	// 桶空了，Wait 应在约 10ms 后返回。
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := lim.Wait(ctx); err != nil {
		t.Fatalf("第二次 Wait 失败: %v", err)
	}
}

// TestLimiterWaitCanceled 覆盖 ctx 取消。
func TestLimiterWaitCanceled(t *testing.T) {
	lim := NewLimiter(0, 1) // 容量0，永远拿不到令牌
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := lim.Wait(ctx)
	if err == nil {
		t.Fatal("ctx 取消应返回错误")
	}
}

// TestTypingDelay 覆盖打字延迟计算。
func TestTypingDelay(t *testing.T) {
	// 文本消息：10字 / 10字每秒 = 1s。
	d := TypingDelay("一二三四五六七八九十", false, false, 10)
	if d != 1*time.Second {
		t.Errorf("文本延迟不符: %v", d)
	}
	// 最小 500ms。
	d = TypingDelay("短", false, false, 10)
	if d < 500*time.Millisecond {
		t.Errorf("最小延迟不符: %v", d)
	}
	// 表情包固定 800ms。
	d = TypingDelay("", true, false, 10)
	if d != 800*time.Millisecond {
		t.Errorf("表情延迟不符: %v", d)
	}
	// 图片固定 1200ms。
	d = TypingDelay("", false, true, 10)
	if d != 1200*time.Millisecond {
		t.Errorf("图片延迟不符: %v", d)
	}
}

// TestSplitResponseShort 覆盖短文本不拆分。
func TestSplitResponseShort(t *testing.T) {
	parts := SplitResponse("你好", 100, 5)
	if len(parts) != 1 || parts[0] != "你好" {
		t.Fatalf("短文本应不拆分: %v", parts)
	}
}

// TestSplitResponseBySentence 覆盖按句子拆分。
func TestSplitResponseBySentence(t *testing.T) {
	text := "第一句。第二句！第三句？"
	parts := SplitResponse(text, 10, 5)
	if len(parts) < 2 {
		t.Fatalf("应按句子拆分: %v", parts)
	}
}

// TestSplitResponseEmpty 覆盖空文本。
func TestSplitResponseEmpty(t *testing.T) {
	if parts := SplitResponse("", 100, 5); len(parts) != 0 {
		t.Fatalf("空文本应返回 nil: %v", parts)
	}
}

// TestSplitResponseMaxSplit 覆盖最大拆分数。
func TestSplitResponseMaxSplit(t *testing.T) {
	text := "一。二。三。四。五。六。七。"
	parts := SplitResponse(text, 5, 3)
	if len(parts) > 3 {
		t.Fatalf("不应超过最大拆分数: %v", parts)
	}
}
