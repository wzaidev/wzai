package quote

import "math/rand"

// defaultRand 是 DecideQuote 在未注入 rng 时使用的随机源。
// 使用全局 rand.Value() 以避免在测试里固定随机种子影响其他包。
func defaultRand() float64 {
	return rand.Float64()
}
