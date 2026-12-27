// retrieval 包的融合与阈值算法。
//
// 对应 Python 版 A_memorix/core/retrieval：
//   - dual_path.py 的 _fuse_ranked_lists_weighted_rrf：RRF 融合；
//   - score_calibration.py：分数校准；
//   - threshold.py：动态阈值。
package retrieval

import (
	"math"
	"sort"
)

// RankedItem 是一个带排名的检索结果项。
type RankedItem struct {
	ID    string
	Score float64
}

// FuseRRF 使用 Reciprocal Rank Fusion 融合多个排序列表。
//
// 对应 Python 版 _fuse_ranked_lists_weighted_rrf：
//
//	rrf_score(item) = sum over lists: weight * (1 / (k + rank))
//
// k 通常取 60，使排名差异在 top 附近有更显著影响。
func FuseRRF(lists [][]RankedItem, weights []float64, k int) []RankedItem {
	if k <= 0 {
		k = 60
	}
	if len(lists) == 0 {
		return nil
	}
	if len(weights) != len(lists) {
		// 均匀权重
		weights = make([]float64, len(lists))
		for i := range weights {
			weights[i] = 1.0 / float64(len(lists))
		}
	}

	type itemState struct {
		score    float64
		original RankedItem
	}
	merged := make(map[string]*itemState)

	for listIdx, list := range lists {
		weight := weights[listIdx]
		for rank, item := range list {
			rankScore := weight * (1.0 / (float64(k) + float64(rank+1)))
			if state, ok := merged[item.ID]; ok {
				state.score += rankScore
			} else {
				merged[item.ID] = &itemState{
					score:    rankScore,
					original: item,
				}
			}
		}
	}

	result := make([]RankedItem, 0, len(merged))
	for _, state := range merged {
		item := state.original
		item.Score = state.score
		result = append(result, item)
	}

	sort.Slice(result, func(i, j int) bool {
		if result[i].Score == result[j].Score {
			return result[i].ID < result[j].ID
		}
		return result[i].Score > result[j].Score
	})

	return result
}

// MinMaxNormalize 对分数列表执行 min-max 归一化。
//
// 对应 Python 版 _normalize_scores_minmax。
func MinMaxNormalize(items []RankedItem) {
	if len(items) == 0 {
		return
	}
	minScore := items[0].Score
	maxScore := items[0].Score
	for _, item := range items[1:] {
		if item.Score < minScore {
			minScore = item.Score
		}
		if item.Score > maxScore {
			maxScore = item.Score
		}
	}
	if maxScore-minScore < 1e-12 {
		for i := range items {
			items[i].Score = 1.0
		}
		return
	}
	range_ := maxScore - minScore
	for i := range items {
		items[i].Score = (items[i].Score - minScore) / range_
	}
}

// ThresholdMethod 是阈值计算方法，对应 Python 版 ThresholdMethod。
type ThresholdMethod string

const (
	ThresholdPercentile   ThresholdMethod = "percentile"
	ThresholdStdDev       ThresholdMethod = "std_dev"
	ThresholdGapDetection ThresholdMethod = "gap_detection"
	ThresholdAdaptive     ThresholdMethod = "adaptive"
)

// ThresholdConfig 是阈值配置，对应 Python 版 ThresholdConfig。
type ThresholdConfig struct {
	Method        ThresholdMethod
	MinThreshold  float64
	MaxThreshold  float64
	Percentile    float64
	StdMultiplier float64
	MinResults    int
}

// DefaultThresholdConfig 返回默认阈值配置。
func DefaultThresholdConfig() ThresholdConfig {
	return ThresholdConfig{
		Method:        ThresholdAdaptive,
		MinThreshold:  0.2,
		MaxThreshold:  0.9,
		Percentile:    60,
		StdMultiplier: 1.5,
		MinResults:    1,
	}
}

// ComputeThreshold 根据分数数组和配置计算阈值。
//
// 对应 Python 版 DynamicThresholdFilter._compute_threshold。
func ComputeThreshold(scores []float64, cfg ThresholdConfig) float64 {
	if len(scores) == 0 {
		return 0
	}

	var threshold float64
	switch cfg.Method {
	case ThresholdPercentile:
		threshold = percentileThreshold(scores, cfg.Percentile)
	case ThresholdStdDev:
		threshold = stdDevThreshold(scores, cfg.StdMultiplier)
	case ThresholdGapDetection:
		threshold = gapDetectionThreshold(scores)
	default: // adaptive
		pct := percentileThreshold(scores, cfg.Percentile)
		std := stdDevThreshold(scores, cfg.StdMultiplier)
		gap := gapDetectionThreshold(scores)
		gapCap := percentileThreshold(scores, 40)
		adaptiveGap := math.Min(gap, gapCap)
		thresholds := []float64{pct, std, adaptiveGap}
		sort.Float64s(thresholds)
		threshold = thresholds[1] // 中位数
	}

	// 限制到 [min, max]
	threshold = math.Max(cfg.MinThreshold, math.Min(cfg.MaxThreshold, threshold))
	return threshold
}

// FilterByThreshold 按阈值过滤结果，保证最少保留 minResults 条。
func FilterByThreshold(items []RankedItem, cfg ThresholdConfig) []RankedItem {
	if len(items) == 0 {
		return nil
	}
	scores := make([]float64, len(items))
	for i, item := range items {
		scores[i] = item.Score
	}
	threshold := ComputeThreshold(scores, cfg)

	filtered := make([]RankedItem, 0, len(items))
	for _, item := range items {
		if item.Score >= threshold {
			filtered = append(filtered, item)
		}
	}

	if len(filtered) < cfg.MinResults {
		// 按分数排序取前 minResults 条
		sorted := make([]RankedItem, len(items))
		copy(sorted, items)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].Score > sorted[j].Score
		})
		end := cfg.MinResults
		if end > len(sorted) {
			end = len(sorted)
		}
		return sorted[:end]
	}
	return filtered
}

// percentileThreshold 计算百分位数阈值。
//
// 对应 Python 版 _percentile_threshold。
func percentileThreshold(scores []float64, percentile float64) float64 {
	if len(scores) == 0 {
		return 0
	}
	sorted := make([]float64, len(scores))
	copy(sorted, scores)
	sort.Float64s(sorted)

	p := percentile / 100.0
	idx := p * float64(len(sorted)-1)
	lower := int(math.Floor(idx))
	upper := int(math.Ceil(idx))
	if lower == upper || upper >= len(sorted) {
		return sorted[lower]
	}
	frac := idx - float64(lower)
	return sorted[lower]*(1-frac) + sorted[upper]*frac
}

// stdDevThreshold 计算标准差阈值：mean - multiplier * std。
//
// 对应 Python 版 _std_dev_threshold。
func stdDevThreshold(scores []float64, multiplier float64) float64 {
	if len(scores) == 0 {
		return 0
	}
	mean := 0.0
	for _, s := range scores {
		mean += s
	}
	mean /= float64(len(scores))

	variance := 0.0
	for _, s := range scores {
		diff := s - mean
		variance += diff * diff
	}
	variance /= float64(len(scores))
	std := math.Sqrt(variance)

	return mean - multiplier*std
}

// gapDetectionThreshold 通过检测分数跳变确定阈值。
//
// 对应 Python 版 _gap_detection_threshold：
// 在降序排列的分数中找到最大断层，阈值取断层两端的中点。
func gapDetectionThreshold(scores []float64) float64 {
	if len(scores) == 0 {
		return 0
	}
	sorted := make([]float64, len(scores))
	copy(sorted, scores)
	sort.Sort(sort.Reverse(sort.Float64Slice(sorted)))

	if len(sorted) < 2 {
		return sorted[0]
	}

	maxGap := 0.0
	maxGapIdx := 0
	for i := 0; i < len(sorted)-1; i++ {
		gap := sorted[i] - sorted[i+1]
		if gap > maxGap {
			maxGap = gap
			maxGapIdx = i
		}
	}
	return (sorted[maxGapIdx] + sorted[maxGapIdx+1]) / 2.0
}

// CalibrateMinMax 将分数 map 通过 min-max 归一化校准。
//
// 对应 Python 版 score_calibration.calibrate_score_map(method="minmax")。
func CalibrateMinMax(scores map[string]float64) map[string]float64 {
	if len(scores) == 0 {
		return scores
	}
	values := make([]float64, 0, len(scores))
	for _, v := range scores {
		values = append(values, v)
	}
	minVal := values[0]
	maxVal := values[0]
	for _, v := range values[1:] {
		if v < minVal {
			minVal = v
		}
		if v > maxVal {
			maxVal = v
		}
	}
	if maxVal-minVal < 1e-12 {
		result := make(map[string]float64, len(scores))
		for k := range scores {
			result[k] = 1.0
		}
		return result
	}
	scale := maxVal - minVal
	result := make(map[string]float64, len(scores))
	for k, v := range scores {
		result[k] = (v - minVal) / scale
	}
	return result
}

// FuseScoreMaps 通过 RRF 融合多个分数 map。
//
// 对应 Python 版 score_calibration.fuse_score_maps(method="weighted_rrf")。
func FuseScoreMaps(scoreMaps []map[string]float64, weights []float64, k int) map[string]float64 {
	if k <= 0 {
		k = 60
	}
	if len(scoreMaps) == 0 {
		return map[string]float64{}
	}
	if len(weights) != len(scoreMaps) {
		weights = make([]float64, len(scoreMaps))
		for i := range weights {
			weights[i] = 1.0 / float64(len(scoreMaps))
		}
	}

	// 收集所有候选 ID
	allIDs := make(map[string]bool)
	for _, sm := range scoreMaps {
		for id := range sm {
			allIDs[id] = true
		}
	}

	result := make(map[string]float64, len(allIDs))
	for id := range allIDs {
		for idx, sm := range scoreMaps {
			score, ok := sm[id]
			if !ok {
				continue
			}
			// 计算该 score 在当前 map 中的排名
			rank := rankInMap(sm, score)
			result[id] += weights[idx] * (1.0 / (float64(k) + float64(rank)))
		}
	}
	return result
}

// rankInMap 返回给定分数在 map 中的降序排名（1-based）。
func rankInMap(scores map[string]float64, target float64) int {
	rank := 1
	for _, v := range scores {
		if v > target {
			rank++
		}
	}
	return rank
}
