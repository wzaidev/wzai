package embedding

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// mockLLMManager 模拟 llm.Manager 的 Embed 方法。
type mockLLMManager struct {
	dimension int
	called    int
}

func (m *mockLLMManager) Embed(texts []string) ([][]float32, error) {
	m.called++
	result := make([][]float32, len(texts))
	for i, text := range texts {
		vec := make([]float32, m.dimension)
		// 用文本长度生成确定性向量
		for j := range vec {
			vec[j] = float32(len(text) + j)
		}
		result[i] = vec
	}
	return result, nil
}

// TestEmbeddingEncode 验证单条嵌入生成。
func TestEmbeddingEncode(t *testing.T) {
	mock := &mockLLMManager{dimension: 4}
	cfg := config.DefaultAMemorixConfig().Embedding
	cfg.Dimension = 4
	cfg.EnableCache = true

	mgr := New(mock, cfg)

	vec, err := mgr.Encode(context.Background(), "hello")
	require.NoError(t, err)
	assert.Len(t, vec, 4)
	assert.Equal(t, int64(1), mgr.Stats()["total_encoded"])
}

// TestEmbeddingCache 验证缓存命中。
func TestEmbeddingCache(t *testing.T) {
	mock := &mockLLMManager{dimension: 4}
	cfg := config.DefaultAMemorixConfig().Embedding
	cfg.Dimension = 4
	cfg.EnableCache = true

	mgr := New(mock, cfg)

	// 第一次调用
	_, err := mgr.Encode(context.Background(), "test text")
	require.NoError(t, err)
	assert.Equal(t, 1, mock.called)

	// 第二次相同文本应命中缓存
	_, err = mgr.Encode(context.Background(), "test text")
	require.NoError(t, err)
	assert.Equal(t, 1, mock.called, "缓存命中后不应再次调用 LLM")

	stats := mgr.Stats()
	assert.Equal(t, int64(1), stats["cache_hits"])
	assert.Equal(t, int64(1), stats["cache_misses"])
}

// TestEmbeddingBatch 验证批量嵌入。
func TestEmbeddingBatch(t *testing.T) {
	mock := &mockLLMManager{dimension: 4}
	cfg := config.DefaultAMemorixConfig().Embedding
	cfg.Dimension = 4
	cfg.BatchSize = 2
	cfg.EnableCache = false

	mgr := New(mock, cfg)

	texts := []string{"a", "b", "c", "d", "e"}
	result, err := mgr.EncodeBatch(context.Background(), texts)
	require.NoError(t, err)
	assert.Len(t, result, 5)
	for _, vec := range result {
		assert.Len(t, vec, 4)
	}
}

// TestEmbeddingDimension 验证维度返回。
func TestEmbeddingDimension(t *testing.T) {
	cfg := config.DefaultAMemorixConfig().Embedding
	cfg.Dimension = 512
	mgr := New(&mockLLMManager{dimension: 512}, cfg)
	assert.Equal(t, 512, mgr.Dimension())
}

// TestEmbeddingClearCache 验证清空缓存。
func TestEmbeddingClearCache(t *testing.T) {
	mock := &mockLLMManager{dimension: 4}
	cfg := config.DefaultAMemorixConfig().Embedding
	cfg.Dimension = 4
	cfg.EnableCache = true

	mgr := New(mock, cfg)
	mgr.Encode(context.Background(), "test")
	assert.Equal(t, 1, mgr.Stats()["cache_size"])

	mgr.ClearCache()
	assert.Equal(t, 0, mgr.Stats()["cache_size"])
}
