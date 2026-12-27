package learn

import (
	"encoding/json"
	"math"
	"math/rand"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPendingBufferDiscardKeepsOrder 覆盖消费批次后顺序不被打乱。
//
// 回归点：旧实现用 map 重建 order，剩余素材的顺序会随机变化。
func TestPendingBufferDiscardKeepsOrder(t *testing.T) {
	b := NewPendingBuffer(25)
	for i := 0; i < 20; i++ {
		id := "m" + strconv.Itoa(i)
		b.Extend(map[string]string{id: "text-" + id})
	}

	b.Discard([]string{"m0", "m1", "m2"})
	snapshot := b.Snapshot()
	require.Len(t, snapshot, 17)
	assert.Equal(t, "text-m3", snapshot[0])
	assert.Equal(t, "text-m19", snapshot[len(snapshot)-1])

	// 顺序必须与插入顺序一致。
	for i, text := range snapshot {
		assert.Equal(t, "text-m"+strconv.Itoa(i+3), text)
	}
}

// TestPendingBufferDiscardKeepsDroppedCount 覆盖消费批次不会抹掉淘汰统计。
//
// 回归点：旧实现在 Discard 里把 droppedCount 清零，容量淘汰的统计会凭空消失。
func TestPendingBufferDiscardKeepsDroppedCount(t *testing.T) {
	b := NewPendingBuffer(2)
	b.Extend(map[string]string{"a": "1", "b": "2", "c": "3"})
	require.Equal(t, 1, b.DroppedCount())

	b.Discard([]string{"a"})
	assert.Equal(t, 1, b.DroppedCount())

	b.Clear()
	assert.Equal(t, 0, b.DroppedCount())
}

// TestPendingBufferConcurrentAccess 覆盖并发读写不产生数据竞争。
//
// 回归点：旧实现的 map/slice 没有任何锁保护，多协程访问会触发 fatal error。
func TestPendingBufferConcurrentAccess(t *testing.T) {
	b := NewPendingBuffer(50)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				id := "w" + strconv.Itoa(worker) + "-" + strconv.Itoa(i)
				b.Extend(map[string]string{id: "payload"})
				_ = b.Snapshot()
				_ = b.Len()
				_ = b.WaitingDetail(10)
				if i%10 == 0 {
					b.Discard([]string{id})
				}
			}
		}(worker)
	}
	wg.Wait()
	assert.LessOrEqual(t, b.Len(), 50)
}

// TestWeightedSampleRespectsWeights 覆盖加权采样确实按权重分布。
//
// 回归点：旧实现总是选择"累计权重过半"的那一项，高 count 的条目几乎永远选不到。
func TestWeightedSampleRespectsWeights(t *testing.T) {
	population := []map[string]any{
		{"id": "heavy", "count": 100},
		{"id": "light", "count": 1},
		{"id": "light2", "count": 1},
		{"id": "light3", "count": 1},
	}

	rng := rand.New(rand.NewSource(20240101))
	heavyHits := 0
	const rounds = 2000
	for i := 0; i < rounds; i++ {
		sample := weightedSampleWithRand(population, 1, rng)
		require.Len(t, sample, 1)
		if sample[0]["id"] == "heavy" {
			heavyHits++
		}
	}
	// 权重比 100:1:1:1 → 归一化后 heavy 权重 5、其余各 1，中签率约 5/8。
	assert.Greater(t, heavyHits, rounds*55/100)
	assert.Less(t, heavyHits, rounds)
}

// TestWeightedSampleNoReplacement 覆盖采样不放回。
func TestWeightedSampleNoReplacement(t *testing.T) {
	population := []map[string]any{
		{"id": "1", "count": 1},
		{"id": "2", "count": 1},
		{"id": "3", "count": 1},
	}
	rng := rand.New(rand.NewSource(7))
	seen := map[string]int{}
	for i := 0; i < 200; i++ {
		sample := weightedSampleWithRand(population, 2, rng)
		require.Len(t, sample, 2)
		assert.NotEqual(t, sample[0]["id"], sample[1]["id"])
		for _, item := range sample {
			seen[item["id"].(string)]++
		}
	}
	assert.Len(t, seen, 3)
}

// TestComputeWeightsSupportsNumericTypes 覆盖 count 的多种数值类型。
//
// 回归点：旧实现只识别 float64/int，int64 等类型会退化成默认权重 1。
func TestComputeWeightsSupportsNumericTypes(t *testing.T) {
	population := []map[string]any{
		{"id": "a", "count": int64(1)},
		{"id": "b", "count": int64(10)},
		{"id": "c", "count": uint32(5)},
		{"id": "d", "count": json.Number("7")},
		{"id": "e", "count": float32(3)},
	}
	weights := computeWeights(population)
	require.Len(t, weights, 5)
	// 最小 count 得 1，最大 count 得 5，中间按比例。
	assert.InDelta(t, 1.0, weights[0], 1e-9)
	assert.InDelta(t, 5.0, weights[1], 1e-9)
	assert.InDelta(t, 1.0+(5.0-1.0)/(10.0-1.0)*4.0, weights[2], 1e-9)
	assert.InDelta(t, 1.0+(7.0-1.0)/(10.0-1.0)*4.0, weights[3], 1e-9)
	assert.InDelta(t, 1.0+(3.0-1.0)/(10.0-1.0)*4.0, weights[4], 1e-9)
	assert.Greater(t, weights[2], weights[4])
}

// TestComputeWeightsHandlesInvalidCounts 覆盖非法 count 的兜底。
func TestComputeWeightsHandlesInvalidCounts(t *testing.T) {
	population := []map[string]any{
		{"id": "neg", "count": -5},
		{"id": "nan", "count": math.NaN()},
		{"id": "inf", "count": math.Inf(1)},
		{"id": "ok", "count": 3},
	}
	weights := computeWeights(population)
	require.Len(t, weights, 4)
	for _, w := range weights {
		assert.False(t, math.IsNaN(w))
		assert.False(t, math.IsInf(w, 0))
	}
}

// TestNormalizeExpressionStyleWithColon 覆盖"使用："写法的归一化。
//
// 回归点：旧实现只去掉"使用"前缀，冒号会留在风格文本里，导致同一风格被当成两种。
func TestNormalizeExpressionStyleWithColon(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"使用 我嘞个xxxx", "我嘞个xxxx"},
		{"使用：我嘞个xxxx", "我嘞个xxxx"},
		{"使用：我嘞个xxxx", "我嘞个xxxx"},
		{"  使用   对对对  ", "对对对"},
		{"使用：", ""},
		{"我嘞个xxxx", "我嘞个xxxx"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, NormalizeExpressionStyle(tt.in), "输入 %q", tt.in)
	}
}

// TestParseExpressionResponseNumericID 覆盖数字 id 的解析。
//
// 回归点：旧实现只接受字符串 id，LLM 输出数字时整条结果被静默丢弃。
func TestParseExpressionResponseNumericID(t *testing.T) {
	raw := `[{"situation":"开心","style":"哈哈","id":3},{"situation":"难过","style":"呜呜","id":"4"}]`
	expressions, jargons := ParseExpressionResponse(raw)
	require.Len(t, expressions, 2)
	assert.Equal(t, "3", expressions[0].SourceID)
	assert.Equal(t, "4", expressions[1].SourceID)
	assert.Empty(t, jargons)
}

// TestParseJargonResponseNumericID 覆盖黑话数字 id 的解析。
func TestParseJargonResponseNumericID(t *testing.T) {
	raw := `[{"content":"yyds","id":7}]`
	jargons := ParseJargonResponse(raw)
	require.Len(t, jargons, 1)
	assert.Equal(t, "7", jargons[0].SourceID)
	assert.Equal(t, "yyds", jargons[0].Content)
}

// TestParseItemID 覆盖 id 解析的边界情况。
func TestParseItemID(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want string
	}{
		{"字符串", "12", "12"},
		{"整型", 12, "12"},
		{"长整型", int64(12), "12"},
		{"浮点整数值", float64(12), "12"},
		{"浮点非整数值", 1.5, "1.5"},
		{"json.Number", json.Number("13"), "13"},
		{"空值", nil, ""},
		{"不支持的类型", []string{"x"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, parseItemID(tt.in))
		})
	}
}

// TestExtractLearningTextTrimsParts 覆盖学习文本提取时去除首尾空白。
//
// 回归点：旧实现直接拼接原始片段，会产生多余空格。
func TestExtractLearningTextTrimsParts(t *testing.T) {
	got := ExtractLearningText([]string{"  hello ", "", "  ", "world  "})
	assert.Equal(t, "hello world", got)
}
