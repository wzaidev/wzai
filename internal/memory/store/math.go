package store

import "math"

// mathLog 是 math.Log 的别名，避免在 store.go 中直接导入 math
// （store.go 已有足够依赖，此处单独文件隔离）。
func mathLog(x float64) float64 { return math.Log(x) }
