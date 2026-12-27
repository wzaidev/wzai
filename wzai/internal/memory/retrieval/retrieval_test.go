package retrieval

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBM25Ranking 验证 BM25 排序的正确性。
func TestBM25Ranking(t *testing.T) {
	idx := NewBM25Index(DefaultBM25Params())

	docs := []BM25Document{
		{ID: "d1", Content: "the quick brown fox jumps over the lazy dog"},
		{ID: "d2", Content: "machine learning is a subset of artificial intelligence"},
		{ID: "d3", Content: "deep learning neural networks machine learning"},
		{ID: "d4", Content: "the lazy dog sleeps all day"},
	}
	for _, doc := range docs {
		idx.AddDocument(doc)
	}

	hits := idx.Search("machine learning", 10)
	require.NotEmpty(t, hits)

	// d3 出现 "machine learning" 两次，应排在 d2 前面
	require.GreaterOrEqual(t, len(hits), 2)
	assert.Equal(t, "d3", hits[0].ID, "出现两次的文档应排第一")
	assert.Equal(t, "d2", hits[1].ID)

	// d1 和 d4 不含查询词，不应出现
	for _, h := range hits {
		assert.True(t, h.ID == "d2" || h.ID == "d3")
	}
}

// TestBM25IDF 验证 IDF 值非负（BM25+ 变体）。
func TestBM25IDF(t *testing.T) {
	// df=0 时 IDF 应为正
	idf := bm25IDF(10, 0)
	assert.True(t, idf > 0)

	// df=N 时 IDF 应为非负
	idf = bm25IDF(10, 10)
	assert.True(t, idf >= 0)

	// df=N/2 时 IDF 应为正
	idf = bm25IDF(10, 5)
	assert.True(t, idf > 0)
}

// TestBM25EmptyQuery 验证空查询返回空结果。
func TestBM25EmptyQuery(t *testing.T) {
	idx := NewBM25Index(DefaultBM25Params())
	idx.AddDocument(BM25Document{ID: "d1", Content: "hello world"})

	hits := idx.Search("", 10)
	assert.Empty(t, hits)
}

// TestBM25NoMatch 验证无匹配时返回空结果。
func TestBM25NoMatch(t *testing.T) {
	idx := NewBM25Index(DefaultBM25Params())
	idx.AddDocument(BM25Document{ID: "d1", Content: "hello world"})
	idx.AddDocument(BM25Document{ID: "d2", Content: "foo bar"})

	hits := idx.Search("nonexistent", 10)
	assert.Empty(t, hits)
}

// TestBM25ChineseTokenization 验证中文分词后的检索。
func TestBM25ChineseTokenization(t *testing.T) {
	idx := NewBM25Index(DefaultBM25Params())
	idx.AddDocument(BM25Document{ID: "d1", Content: "记忆检索系统"})
	idx.AddDocument(BM25Document{ID: "d2", Content: "数据库查询优化"})

	hits := idx.Search("记忆", 10)
	require.NotEmpty(t, hits)
	assert.Equal(t, "d1", hits[0].ID)
}

// TestRRFFusion 验证 RRF 融合的排序性质。
func TestRRFFusion(t *testing.T) {
	// 向量检索结果
	vectorList := []RankedItem{
		{ID: "a", Score: 0.9},
		{ID: "b", Score: 0.7},
		{ID: "c", Score: 0.5},
	}
	// BM25 检索结果
	sparseList := []RankedItem{
		{ID: "b", Score: 0.8},
		{ID: "c", Score: 0.6},
		{ID: "d", Score: 0.4},
	}

	fused := FuseRRF([][]RankedItem{vectorList, sparseList}, []float64{0.7, 0.3}, 60)
	require.NotEmpty(t, fused)

	// b 在两个列表中都靠前，应获得高 RRF 分数
	assert.Equal(t, "b", fused[0].ID)

	// d 只在 sparse 列表中，应在靠后位置
	found := false
	for _, item := range fused {
		if item.ID == "d" {
			found = true
		}
	}
	assert.True(t, found, "d 应出现在融合结果中")
}

// TestRRFSingleList 验证单列表 RRF 不改变相对顺序。
func TestRRFSingleList(t *testing.T) {
	list := []RankedItem{
		{ID: "a", Score: 0.9},
		{ID: "b", Score: 0.7},
		{ID: "c", Score: 0.5},
	}
	fused := FuseRRF([][]RankedItem{list}, []float64{1.0}, 60)
	require.Len(t, fused, 3)
	assert.Equal(t, "a", fused[0].ID)
	assert.Equal(t, "b", fused[1].ID)
	assert.Equal(t, "c", fused[2].ID)
}

// TestRRFEmptyLists 验证空输入。
func TestRRFEmptyLists(t *testing.T) {
	result := FuseRRF(nil, nil, 60)
	assert.Empty(t, result)
}

// TestRRFRankAdvantage 验证排名靠前的项获得更高分数。
func TestRRFRankAdvantage(t *testing.T) {
	// rank 1 的项应比 rank 2 的项分数高
	list := []RankedItem{
		{ID: "top", Score: 0.99},
		{ID: "second", Score: 0.98},
	}
	fused := FuseRRF([][]RankedItem{list}, []float64{1.0}, 60)
	assert.Equal(t, "top", fused[0].ID)
	assert.Greater(t, fused[0].Score, fused[1].Score)
}

// TestMinMaxNormalize 验证 min-max 归一化。
func TestMinMaxNormalize(t *testing.T) {
	items := []RankedItem{
		{ID: "a", Score: 1.0},
		{ID: "b", Score: 0.5},
		{ID: "c", Score: 0.0},
	}
	MinMaxNormalize(items)
	assert.InDelta(t, 1.0, items[0].Score, 1e-6)
	assert.InDelta(t, 0.5, items[1].Score, 1e-6)
	assert.InDelta(t, 0.0, items[2].Score, 1e-6)
}

// TestMinMaxNormalizeConstant 验证常分数归一化为 1.0。
func TestMinMaxNormalizeConstant(t *testing.T) {
	items := []RankedItem{
		{ID: "a", Score: 0.5},
		{ID: "b", Score: 0.5},
	}
	MinMaxNormalize(items)
	assert.InDelta(t, 1.0, items[0].Score, 1e-6)
	assert.InDelta(t, 1.0, items[1].Score, 1e-6)
}

// TestPercentileThreshold 验证百分位数阈值。
func TestPercentileThreshold(t *testing.T) {
	scores := []float64{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 1.0}

	// 50 百分位 = 中位数 = 0.55
	threshold := percentileThreshold(scores, 50)
	assert.InDelta(t, 0.55, threshold, 0.01)

	// 100 百分位 = 最大值
	threshold = percentileThreshold(scores, 100)
	assert.InDelta(t, 1.0, threshold, 1e-6)

	// 0 百分位 = 最小值
	threshold = percentileThreshold(scores, 0)
	assert.InDelta(t, 0.1, threshold, 1e-6)
}

// TestStdDevThreshold 验证标准差阈值。
func TestStdDevThreshold(t *testing.T) {
	scores := []float64{0.9, 0.8, 0.7, 0.6, 0.5}

	threshold := stdDevThreshold(scores, 1.0)
	mean := 0.7
	std := stdOf(scores)
	expected := mean - 1.0*std
	assert.InDelta(t, expected, threshold, 1e-6)
}

// TestGapDetectionThreshold 验证跳变检测阈值。
func TestGapDetectionThreshold(t *testing.T) {
	// 在 0.8 和 0.3 之间有最大跳变
	scores := []float64{0.9, 0.8, 0.3, 0.2, 0.1}
	threshold := gapDetectionThreshold(scores)
	// 阈值应在 0.8 和 0.3 的中点附近
	assert.InDelta(t, 0.55, threshold, 1e-6)
}

// TestComputeThresholdAdaptive 验证自适应阈值在 [min, max] 范围内。
func TestComputeThresholdAdaptive(t *testing.T) {
	scores := []float64{0.9, 0.8, 0.7, 0.6, 0.5, 0.4, 0.3}
	cfg := ThresholdConfig{
		Method:        ThresholdAdaptive,
		MinThreshold:  0.2,
		MaxThreshold:  0.9,
		Percentile:    60,
		StdMultiplier: 1.5,
		MinResults:    1,
	}
	threshold := ComputeThreshold(scores, cfg)
	assert.GreaterOrEqual(t, threshold, cfg.MinThreshold)
	assert.LessOrEqual(t, threshold, cfg.MaxThreshold)
}

// TestFilterByThresholdMinResults 验证最少保留结果数。
func TestFilterByThresholdMinResults(t *testing.T) {
	items := []RankedItem{
		{ID: "a", Score: 0.9},
		{ID: "b", Score: 0.1},
		{ID: "c", Score: 0.05},
	}
	cfg := ThresholdConfig{
		Method:       ThresholdPercentile,
		MinThreshold: 0.0,
		MaxThreshold: 1.0,
		Percentile:   50,
		MinResults:   2,
	}
	filtered := FilterByThreshold(items, cfg)
	assert.GreaterOrEqual(t, len(filtered), 2)
}

// TestCalibrateMinMax 验证分数 map 的 min-max 校准。
func TestCalibrateMinMax(t *testing.T) {
	scores := map[string]float64{
		"a": 10.0,
		"b": 5.0,
		"c": 0.0,
	}
	calibrated := CalibrateMinMax(scores)
	assert.InDelta(t, 1.0, calibrated["a"], 1e-6)
	assert.InDelta(t, 0.5, calibrated["b"], 1e-6)
	assert.InDelta(t, 0.0, calibrated["c"], 1e-6)
}

// TestFuseScoreMaps 验证分数 map 的 RRF 融合。
func TestFuseScoreMaps(t *testing.T) {
	semantic := map[string]float64{
		"a": 0.9,
		"b": 0.7,
		"c": 0.5,
	}
	sparse := map[string]float64{
		"b": 0.8,
		"c": 0.6,
		"d": 0.4,
	}

	fused := FuseScoreMaps([]map[string]float64{semantic, sparse}, []float64{0.7, 0.3}, 60)

	// b 在两个 map 中都靠前，应获得最高融合分数
	topID := ""
	topScore := math.Inf(-1)
	for id, score := range fused {
		if score > topScore {
			topScore = score
			topID = id
		}
	}
	assert.Equal(t, "b", topID, "在两个通道都靠前的项应获得最高融合分数")
}

// TestFuseScoreMapsEmpty 验证空输入。
func TestFuseScoreMapsEmpty(t *testing.T) {
	result := FuseScoreMaps(nil, nil, 60)
	assert.Empty(t, result)
}

// 辅助函数
func stdOf(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	mean := 0.0
	for _, v := range values {
		mean += v
	}
	mean /= float64(len(values))
	variance := 0.0
	for _, v := range values {
		diff := v - mean
		variance += diff * diff
	}
	variance /= float64(len(values))
	return math.Sqrt(variance)
}
