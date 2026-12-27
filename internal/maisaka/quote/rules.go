package quote

// 本文件移植 src/maisaka/quote/rules.py。
//
// 群聊与私聊固定引用概率，使用统一计数器快照。

import "math"

// QuoteProbability 群聊引用概率，八类基础概率乘以频率档位和目标距离系数。
//
// 对应 Python 的 quote_probability。
func QuoteProbability(textLength int, previousSenderSelf bool, previousSeconds float64, frequency Frequency, targetDistance int) float64 {
	if targetDistance < 0 {
		panic("引用目标距离不能为负数")
	}
	if frequency == FrequencyNever {
		return 0
	}
	if frequency != FrequencyOccasionally && frequency != FrequencyOften {
		panic("未知的群聊引用频率：" + string(frequency))
	}

	var probability float64
	switch {
	case textLength == 0 && previousSenderSelf && previousSeconds <= 3:
		probability = 0.005913471588878362
	case textLength == 0 && previousSenderSelf:
		probability = 0.013812173277286514
	case textLength == 0 && previousSeconds <= 60:
		probability = 0.025472825783009516
	case textLength == 0:
		probability = 0.0108627046866078
	case previousSenderSelf && previousSeconds <= 3:
		probability = 0.011765162067321502
	case previousSenderSelf:
		probability = 0.07760369512696548
	case textLength <= 50:
		probability = 0.20934408508581265
	default:
		probability = 0.08614950202149084
	}

	var distanceMultiplier float64
	switch {
	case targetDistance == 0:
		distanceMultiplier = 0.5
	case targetDistance <= 2:
		distanceMultiplier = 1.0
	case targetDistance <= 5:
		distanceMultiplier = 1.1
	default:
		distanceMultiplier = 1.5
	}

	freqMultiplier := 1.0
	if frequency == FrequencyOften {
		freqMultiplier = 2.0
	}
	return minFloat64(1.0, probability*freqMultiplier*distanceMultiplier)
}

// PrivateQuoteProbability 私聊固定公式，距离参数为中间隔的消息数。
//
// 对应 Python 的 private_quote_probability。
func PrivateQuoteProbability(textLength int, previousSenderSelf bool, previousSeconds float64, previousBurst, targetDistance int, frequency Frequency) float64 {
	if targetDistance < 0 {
		panic("引用目标距离不能为负数")
	}
	if frequency == FrequencyNever {
		return 0
	}
	if frequency != FrequencyOccasionally && frequency != FrequencyOften {
		panic("未知的私聊引用频率：" + string(frequency))
	}

	z := -4.176576611204103
	if previousSenderSelf {
		if previousSeconds <= 3 {
			z += -2.0390866101745555
		} else {
			z += 0.407259409803155
		}
	} else {
		burst := previousBurst
		if burst < 1 {
			burst = 1
		}
		if burst > 16 {
			burst = 16
		}
		z += 0.6811570734750046 * math.Log2(float64(burst))
	}
	if textLength == 0 {
		z -= 3.4527659205203576
	}

	dist := targetDistance + 1
	if dist > 32 {
		dist = 32
	}
	z += 0.521800209819322 * math.Log2(float64(dist))

	probability := 1.0 / (1.0 + math.Exp(-z))
	freqMultiplier := 1.0
	if frequency == FrequencyOften {
		freqMultiplier = 2.0
	}
	return minFloat64(1.0, probability*freqMultiplier)
}

// DecideQuote 窗口内按公式抽签，窗口外或历史目标无序号时引用；不引用档优先。
//
// 对应 Python 的 decide_quote。返回 (是否引用, 概率)。
// rng 为 nil 时使用全局数学随机源。
func DecideQuote(ctx *Context, botUserID, text string, frequency Frequency, isGroup bool, rng func() float64) (bool, float64) {
	if frequency == FrequencyNever {
		return false, 0
	}
	if frequency != FrequencyOccasionally && frequency != FrequencyOften {
		panic("未知的引用频率：" + string(frequency))
	}
	if ctx == nil || ctx.TargetDistance == nil {
		return true, 1.0
	}

	textLength := len(trimSpaceRunes(text))
	previousSenderSelf := ctx.PreviousSenderID == botUserID
	targetDistance := *ctx.TargetDistance

	var probability float64
	if isGroup {
		probability = QuoteProbability(textLength, previousSenderSelf, ctx.PreviousSeconds, frequency, targetDistance)
	} else {
		probability = PrivateQuoteProbability(textLength, previousSenderSelf, ctx.PreviousSeconds, ctx.PreviousBurst, targetDistance, frequency)
	}

	if rng == nil {
		rng = defaultRand
	}
	return rng() < probability, probability
}

// ---- 极小工具 ----

func minFloat64(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func maxFloat64(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// trimSpaceRunes 去掉首尾空白（按 rune）。
func trimSpaceRunes(s string) string {
	r := []rune(s)
	start, end := 0, len(r)
	for start < end && isSpaceRune(r[start]) {
		start++
	}
	for end > start && isSpaceRune(r[end-1]) {
		end--
	}
	return string(r[start:end])
}

func isSpaceRune(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f'
}
