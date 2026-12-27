package quote

import (
	"math"
	"testing"
)

// 测试引用概率规则。对应 Python 的 quote_probability / private_quote_probability / decide_quote。

func TestQuoteProbability_NeverReturnsZero(t *testing.T) {
	if p := QuoteProbability(10, false, 10, FrequencyNever, 1); p != 0 {
		t.Fatalf("never 应返回 0，实际 %f", p)
	}
}

func TestQuoteProbability_GroupFormulas(t *testing.T) {
	// 短文本、他人、<=50 字 -> 0.20934408508581265
	p := QuoteProbability(30, false, 10, FrequencyOccasionally, 1)
	if math.Abs(p-0.20934408508581265) > 1e-9 {
		t.Fatalf("群聊短文本他人概率应为 0.2093，实际 %f", p)
	}
	// often 档翻倍
	pOften := QuoteProbability(30, false, 10, FrequencyOften, 1)
	if math.Abs(pOften-p*2) > 1e-9 {
		t.Fatalf("often 应翻倍，occasionally=%f often=%f", p, pOften)
	}
	// 长文本、他人 -> 0.08614950202149084
	pLong := QuoteProbability(100, false, 10, FrequencyOccasionally, 1)
	if math.Abs(pLong-0.08614950202149084) > 1e-9 {
		t.Fatalf("群聊长文本他人概率应为 0.0861，实际 %f", pLong)
	}
}

func TestQuoteProbability_DistanceMultiplier(t *testing.T) {
	base := QuoteProbability(30, false, 10, FrequencyOccasionally, 1)    // distance<=2 -> 1.0
	dist0 := QuoteProbability(30, false, 10, FrequencyOccasionally, 0)   // -> 0.5
	dist5 := QuoteProbability(30, false, 10, FrequencyOccasionally, 5)   // -> 1.1
	dist10 := QuoteProbability(30, false, 10, FrequencyOccasionally, 10) // -> 1.5
	if math.Abs(dist0-base*0.5) > 1e-9 {
		t.Fatalf("distance=0 应乘 0.5，base=%f dist0=%f", base, dist0)
	}
	if math.Abs(dist5-base*1.1) > 1e-9 {
		t.Fatalf("distance=5 应乘 1.1，base=%f dist5=%f", base, dist5)
	}
	if math.Abs(dist10-base*1.5) > 1e-9 {
		t.Fatalf("distance=10 应乘 1.5，base=%f dist10=%f", base, dist10)
	}
}

func TestPrivateQuoteProbability_Formula(t *testing.T) {
	p := PrivateQuoteProbability(10, false, 10, 1, 1, FrequencyOccasionally)
	if p <= 0 || p > 1 {
		t.Fatalf("私聊概率应在 (0,1]，实际 %f", p)
	}
	// never 返回 0
	if p := PrivateQuoteProbability(10, false, 10, 1, 1, FrequencyNever); p != 0 {
		t.Fatalf("never 应返回 0")
	}
}

func TestDecideQuote_NeverReturnsFalse(t *testing.T) {
	ok, p := DecideQuote(&Context{TargetDistance: intPtr(1)}, "bot", "hello", FrequencyNever, true, func() float64 { return 0 })
	if ok || p != 0 {
		t.Fatalf("never 应不引用")
	}
}

func TestDecideQuote_OutsideWindowAlwaysQuotes(t *testing.T) {
	ok, p := DecideQuote(nil, "bot", "hello", FrequencyOccasionally, true, func() float64 { return 0 })
	if !ok || p != 1.0 {
		t.Fatalf("窗口外应引用，概率 1.0")
	}
	ok2, _ := DecideQuote(&Context{TargetDistance: nil}, "bot", "hello", FrequencyOften, false, func() float64 { return 0 })
	if !ok2 {
		t.Fatal("距离为 nil（超出窗口）应引用")
	}
}

func TestDecideQuote_DeterministicRNG(t *testing.T) {
	ctx := &Context{TargetDistance: intPtr(1), PreviousSenderID: "other", PreviousSeconds: 10}
	// rng 返回 0 应引用（0 < probability）
	ok, _ := DecideQuote(ctx, "bot", "hello world", FrequencyOccasionally, true, func() float64 { return 0 })
	if !ok {
		t.Fatal("rng=0 < probability 应引用")
	}
	// rng 返回 1 应不引用
	ok2, _ := DecideQuote(ctx, "bot", "hello world", FrequencyOccasionally, true, func() float64 { return 1 })
	if ok2 {
		t.Fatal("rng=1 >= probability 应不引用")
	}
}

func intPtr(i int) *int { return &i }
