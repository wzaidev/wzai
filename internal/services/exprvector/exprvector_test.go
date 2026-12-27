package exprvector

import (
	"math"
	"testing"
)

// TestCosineSimilarity 覆盖余弦相似度计算。
func TestCosineSimilarity(t *testing.T) {
	tests := []struct {
		name string
		a    []float32
		b    []float32
		want float64
	}{
		{"相同向量", []float32{1, 0, 0}, []float32{1, 0, 0}, 1.0},
		{"正交向量", []float32{1, 0, 0}, []float32{0, 1, 0}, 0.0},
		{"相反向量", []float32{1, 0}, []float32{-1, 0}, -1.0},
		{"45度", []float32{1, 0}, []float32{1, 1}, 1 / math.Sqrt2},
		{"零向量", []float32{0, 0}, []float32{1, 0}, 0},
		{"不同长度", []float32{1, 0}, []float32{1}, 0},
		{"空向量", []float32{}, []float32{}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CosineSimilarity(tt.a, tt.b)
			if math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("CosineSimilarity() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestIndexUpsertAndSearch 覆盖写入与检索。
func TestIndexUpsertAndSearch(t *testing.T) {
	// 使用固定嵌入函数：把文本哈希为固定维度向量。
	embed := func(text string) ([]float32, error) {
		// 简单方案：相同文本返回相同向量。
		vec := make([]float32, 4)
		for i, b := range []byte(text) {
			vec[i%4] += float32(b)
		}
		// 归一化。
		var sum float32
		for _, v := range vec {
			sum += v * v
		}
		if sum == 0 {
			return vec, nil
		}
		sqrt := float32(math.Sqrt(float64(sum)))
		for i := range vec {
			vec[i] /= sqrt
		}
		return vec, nil
	}
	idx := NewIndex("", embed)
	items := []UpsertItem{
		{ID: 1, Situation: "开心", Style: "哈哈大笑"},
		{ID: 2, Situation: "开心", Style: "太棒了"},
		{ID: 3, Situation: "难过", Style: "呜呜呜"},
	}
	if err := idx.Upsert(items); err != nil {
		// path 为空时 Save 会失败，但内存索引已写入。
		_ = err
	}
	if idx.Count() != 3 {
		t.Errorf("索引数量不符: %d", idx.Count())
	}
	// 检索：用 "开心" 应该能命中相关项。
	hits := idx.Search("开心", 2, 0)
	if len(hits) == 0 {
		t.Fatal("检索应返回结果")
	}
	// 第一个命中的 score 应该 > 0。
	if hits[0].Score <= 0 {
		t.Errorf("最高相似度应 > 0: %v", hits[0].Score)
	}
}

// TestIndexSearchEmpty 覆盖空索引检索。
func TestIndexSearchEmpty(t *testing.T) {
	idx := NewIndex("", func(string) ([]float32, error) { return []float32{1}, nil })
	hits := idx.Search("test", 5, 0)
	if len(hits) != 0 {
		t.Errorf("空索引应返回空结果: %d", len(hits))
	}
}
