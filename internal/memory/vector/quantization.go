// Package vector 实现记忆系统使用的向量索引、余弦相似度与标量量化。
//
// 对应 Python 版 A_memorix/core/utils/quantization.py 与
// A_memorix/core/storage/vector_store.py 中与算法相关的部分：
//   - int8 标量量化（min/max 归一化到 255 级）
//   - L2 归一化后以点积等价余弦相似度
//   - 双向量池（段落池 / 图池）
package vector

import (
	"fmt"
	"math"
)

// QuantizationType 是向量量化类型，对应 Python 版 QuantizationType。
type QuantizationType string

const (
	// QuantFloat32 表示不量化。
	QuantFloat32 QuantizationType = "float32"
	// QuantInt8 表示 int8 标量量化（SQ8）。
	QuantInt8 QuantizationType = "int8"
)

// ParseQuantizationType 解析配置中的量化类型。
func ParseQuantizationType(s string) QuantizationType {
	switch QuantizationType(s) {
	case QuantFloat32:
		return QuantFloat32
	case QuantInt8:
		return QuantInt8
	default:
		return QuantInt8
	}
}

// Quantized 是一条 int8 量化后的向量及其反量化参数。
//
// Python 版使用全局字典隐式保存 min/max；Go 版显式携带参数，避免隐式状态。
type Quantized struct {
	Codes []int8
	Min   float64
	Max   float64
	Scale float64
	Dim   int
}

// QuantizeInt8 执行标量量化：float32 -> int8。
//
// 算法与 Python 版 _scalar_quantize_int8 一致：
//  1. 取向量最小/最大值；
//  2. 归一化到 [0, 255]；
//  3. 减去 128 后四舍五入并转换为 int8。
func QuantizeInt8(vector []float32) (Quantized, error) {
	if len(vector) == 0 {
		return Quantized{}, fmt.Errorf("向量为空，无法量化")
	}
	minVal, maxVal := float64(vector[0]), float64(vector[0])
	for _, value := range vector[1:] {
		f := float64(value)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return Quantized{}, fmt.Errorf("向量包含非有限值")
		}
		if f < minVal {
			minVal = f
		}
		if f > maxVal {
			maxVal = f
		}
	}

	q := Quantized{
		Codes: make([]int8, len(vector)),
		Min:   minVal,
		Max:   maxVal,
		Dim:   len(vector),
	}
	if maxVal == minVal {
		// Python 版在极值相等时返回全零，反量化时再按 min 还原。
		q.Scale = 0
		return q, nil
	}
	q.Scale = (maxVal - minVal) / 255.0
	for i, value := range vector {
		normalized := (float64(value) - minVal) / q.Scale
		code := math.Round(normalized) - 128.0
		if code < -128 {
			code = -128
		}
		if code > 127 {
			code = 127
		}
		q.Codes[i] = int8(code)
	}
	return q, nil
}

// DequantizeInt8 执行标量反量化：int8 -> float32。
func DequantizeInt8(q Quantized) ([]float32, error) {
	if q.Dim != len(q.Codes) {
		return nil, fmt.Errorf("量化向量维度不一致: dim=%d codes=%d", q.Dim, len(q.Codes))
	}
	out := make([]float32, len(q.Codes))
	if q.Scale == 0 {
		for i := range out {
			out[i] = float32(q.Min)
		}
		return out, nil
	}
	for i, code := range q.Codes {
		value := (float64(code) + 128.0) * q.Scale
		out[i] = float32(value + q.Min)
	}
	return out, nil
}

// QuantizationErrorBound 返回标量量化的最大绝对误差上界。
//
// 每维误差不超过半个量化步长，即 (max-min)/510。
func QuantizationErrorBound(q Quantized) float64 {
	if q.Scale == 0 {
		return 0
	}
	return q.Scale / 2.0
}

// Cosine 计算两个向量的余弦相似度。
//
// 零向量返回 0，避免除零。
func Cosine(a, b []float32) (float64, error) {
	if len(a) != len(b) {
		return 0, fmt.Errorf("向量维度不一致: %d vs %d", len(a), len(b))
	}
	if len(a) == 0 {
		return 0, fmt.Errorf("向量为空")
	}
	var dot, normA, normB float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		normA += x * x
		normB += y * y
	}
	if normA == 0 || normB == 0 {
		return 0, nil
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB)), nil
}

// Normalize 返回 L2 归一化后的新向量。
//
// Python 版 VectorStore 在写入和查询时都执行 normalize_L2，使内积等价余弦。
func Normalize(vector []float32) []float32 {
	out := make([]float32, len(vector))
	var sum float64
	for _, value := range vector {
		sum += float64(value) * float64(value)
	}
	if sum == 0 {
		copy(out, vector)
		return out
	}
	norm := math.Sqrt(sum)
	for i, value := range vector {
		out[i] = float32(float64(value) / norm)
	}
	return out
}
