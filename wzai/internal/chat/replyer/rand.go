package replyer

import "math/rand"

// globalRandFloat 使用 math/rand 全局实例生成 [0,1) 随机数。
//
// 在测试中可通过 SelectTemporaryReplyStyle 的 randFloat 参数注入确定性来源。
func globalRandFloat() float64 { return rand.Float64() }
