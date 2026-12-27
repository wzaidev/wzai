package vector

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCosineBasic 验证余弦相似度的基本性质。
func TestCosineBasic(t *testing.T) {
	a := []float32{1, 0, 0}
	b := []float32{1, 0, 0}
	score, err := Cosine(a, b)
	require.NoError(t, err)
	assert.InDelta(t, 1.0, score, 1e-6)

	c := []float32{0, 1, 0}
	score, err = Cosine(a, c)
	require.NoError(t, err)
	assert.InDelta(t, 0.0, score, 1e-6)

	d := []float32{-1, 0, 0}
	score, err = Cosine(a, d)
	require.NoError(t, err)
	assert.InDelta(t, -1.0, score, 1e-6)
}

// TestCosineDimensionMismatch 验证维度不一致时返回错误。
func TestCosineDimensionMismatch(t *testing.T) {
	_, err := Cosine([]float32{1, 2}, []float32{1})
	assert.Error(t, err)
}

// TestQuantizeDequantizeRoundTrip 验证 int8 量化的反量化误差在理论界内。
func TestQuantizeDequantizeRoundTrip(t *testing.T) {
	vec := []float32{0.1, -0.5, 0.8, 0.3, -0.2, 1.0, 0.0, -0.9}
	q, err := QuantizeInt8(vec)
	require.NoError(t, err)

	recovered, err := DequantizeInt8(q)
	require.NoError(t, err)

	// 量化误差上界 = scale/2
	bound := QuantizationErrorBound(q)
	for i := range vec {
		diff := math.Abs(float64(vec[i]) - float64(recovered[i]))
		assert.LessOrEqual(t, diff, bound+1e-6,
			"维度 %d 反量化误差 %v 超过上界 %v", i, diff, bound)
	}
}

// TestQuantizeConstantVector 验证常向量的退化情况。
func TestQuantizeConstantVector(t *testing.T) {
	vec := []float32{0.5, 0.5, 0.5}
	q, err := QuantizeInt8(vec)
	require.NoError(t, err)
	assert.Equal(t, 0.0, q.Scale)

	recovered, err := DequantizeInt8(q)
	require.NoError(t, err)
	for _, v := range recovered {
		assert.InDelta(t, 0.5, v, 1e-6)
	}
}

// TestNormalize 验证 L2 归一化。
func TestNormalize(t *testing.T) {
	vec := []float32{3, 4}
	norm := Normalize(vec)
	var sum float64
	for _, v := range norm {
		sum += float64(v) * float64(v)
	}
	assert.InDelta(t, 1.0, sum, 1e-6)
}

// TestQuantizationErrorBoundConsistency 验证量化误差界与实测最大误差一致。
func TestQuantizationErrorBoundConsistency(t *testing.T) {
	vec := []float32{0.12, -0.34, 0.56, -0.78, 0.91, -0.23, 0.45, -0.67}
	q, err := QuantizeInt8(vec)
	require.NoError(t, err)

	recovered, err := DequantizeInt8(q)
	require.NoError(t, err)

	bound := QuantizationErrorBound(q)
	maxErr := 0.0
	for i := range vec {
		diff := math.Abs(float64(vec[i]) - float64(recovered[i]))
		if diff > maxErr {
			maxErr = diff
		}
	}
	assert.LessOrEqual(t, maxErr, bound+1e-6)
}

// TestIndexSearch 验证向量索引的检索排序。
func TestIndexSearch(t *testing.T) {
	idx, err := NewIndex(3)
	require.NoError(t, err)

	require.NoError(t, idx.Add("a", []float32{1, 0, 0}))
	require.NoError(t, idx.Add("b", []float32{0, 1, 0}))
	require.NoError(t, idx.Add("c", []float32{0.9, 0.1, 0}))

	hits, err := idx.Search([]float32{1, 0, 0}, 2, nil)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.Equal(t, "a", hits[0].ID)
	assert.InDelta(t, 1.0, hits[0].Score, 1e-6)
}

// TestIndexSearchWithAllowedIDs 验证集合过滤。
func TestIndexSearchWithAllowedIDs(t *testing.T) {
	idx, err := NewIndex(2)
	require.NoError(t, err)
	require.NoError(t, idx.Add("a", []float32{1, 0}))
	require.NoError(t, idx.Add("b", []float32{1, 0}))
	require.NoError(t, idx.Add("c", []float32{1, 0}))

	allowed := map[string]bool{"b": true, "c": true}
	hits, err := idx.Search([]float32{1, 0}, 10, allowed)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	for _, h := range hits {
		assert.True(t, h.ID == "b" || h.ID == "c")
	}
}

// TestDualPools 验证双向量池独立检索。
func TestDualPools(t *testing.T) {
	pools, err := NewDualPools(2)
	require.NoError(t, err)
	require.NoError(t, pools.Paragraph.Add("p1", []float32{1, 0}))
	require.NoError(t, pools.Graph.Add("g1", []float32{0, 1}))

	paraHits, err := pools.Paragraph.Search([]float32{1, 0}, 1, nil)
	require.NoError(t, err)
	require.Len(t, paraHits, 1)
	assert.Equal(t, "p1", paraHits[0].ID)

	graphHits, err := pools.Graph.Search([]float32{0, 1}, 1, nil)
	require.NoError(t, err)
	require.Len(t, graphHits, 1)
	assert.Equal(t, "g1", graphHits[0].ID)
}
