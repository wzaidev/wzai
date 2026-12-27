package embedding

// 嵌入管理器的失败语义与缓存语义回归测试（manager.go）。
//
// 覆盖两个曾经真实存在的缺陷：
//   - provider 失败/返回坏数据时，错误被吞掉或坏向量被放行 ——
//     坏向量一旦写进向量池，就会**静默污染相似度检索**：
//     记忆能被搜到，却永远排在错误的位置；
//   - provider 复用同一个缓冲区时，Manager 把 provider 的切片**直接**返回给调用方
//     并原样缓存，于是第二次调用会把第一次拿到的向量内容改掉 ——
//     之前写入向量池的向量会在内存里被悄悄改写。
//
// 另外覆盖：provider 返回的向量维度与配置不符时必须报错，
// 而不是把一个维度不对的向量交给向量池（向量池会拒绝它，
// 于是错误延后到别处才暴露，排查线索全丢）。

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// errProvider 是「总是失败」的嵌入 provider 假件。
type errProvider struct {
	err   error
	calls int
}

func (p *errProvider) Embed(texts []string) ([][]float32, error) {
	p.calls++
	return nil, p.err
}

// countingProvider 是记录调用次数的确定性 provider。
//
// 同一个文本永远得到同一个向量；不同文本得到不同向量。
type countingProvider struct {
	mu    sync.Mutex
	calls int
	// texts 记录每次调用收到的文本。
	texts [][]string
}

func (p *countingProvider) Embed(texts []string) ([][]float32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.texts = append(p.texts, append([]string(nil), texts...))
	out := make([][]float32, 0, len(texts))
	for _, text := range texts {
		out = append(out, deterministicVector(text))
	}
	return out, nil
}

// deterministicVector 由文本内容派生一个确定性向量。
//
// 必须依赖**内容**而不是长度：两个长度相同但内容不同的文本
// 也必须得到不同的向量，否则「不同文本不撞车」根本测不出来。
func deterministicVector(text string) []float32 {
	sum := sha256.Sum256([]byte(text))
	vec := make([]float32, 4)
	for j := range vec {
		vec[j] = float32(sum[j]) / 255.0
	}
	return vec
}

func (p *countingProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// reuseBufProvider 复用同一个缓冲区返回向量 —— 模拟「provider 内部有共享缓冲」
// 的真实实现（很多 HTTP/SDK 客户端都是这样）。
type reuseBufProvider struct {
	buf   []float32
	calls int
}

func (p *reuseBufProvider) Embed(texts []string) ([][]float32, error) {
	p.calls++
	if p.buf == nil {
		p.buf = make([]float32, 4)
	}
	for i := range texts {
		for j := range p.buf {
			p.buf[j] = float32(len(texts[i]) + j)
		}
	}
	return [][]float32{p.buf}, nil
}

// wrongDimProvider 总是返回维度不对的向量。
type wrongDimProvider struct{}

func (p *wrongDimProvider) Embed(texts []string) ([][]float32, error) {
	return [][]float32{{1, 2, 3}}, nil // 维度 3，而配置期望 4
}

// TestEmbeddingProviderFailureIsSurfaced 验证 provider 的失败
// 必须**以错误的形式返回给调用方**，而不是被吞掉或变成一个坏向量。
func TestEmbeddingProviderFailureIsSurfaced(t *testing.T) {
	ctx := context.Background()

	t.Run("provider 返回网络错误", func(t *testing.T) {
		cause := errors.New("network error: connection refused")
		provider := &errProvider{err: cause}
		mgr := New(provider, embeddingConfig(4))

		vec, err := mgr.Encode(ctx, "要嵌入的文本")
		require.Error(t, err, "provider 失败必须返回错误，不能被吞掉")
		assert.Nil(t, vec, "失败时不得返回向量（否则会污染向量池）")
		assert.ErrorIs(t, err, cause, "错误必须包裹原始原因，调用方才能判断原因")
		assert.Contains(t, err.Error(), "connection refused",
			"错误信息应提到具体原因，实际: %v", err)

		// 失败状态必须可观测（降级原因里带着原始原因）。
		assert.True(t, mgr.IsDegraded(), "provider 失败后应进入降级态")
		assert.Contains(t, mgr.DegradedReason(), "connection refused",
			"降级原因应保留原始原因，实际: %q", mgr.DegradedReason())
	})

	t.Run("provider 返回空结果", func(t *testing.T) {
		mgr := New(&emptyProvider{}, embeddingConfig(4))

		vec, err := mgr.Encode(ctx, "文本")
		require.Error(t, err, "provider 返回空结果必须报错")
		assert.Nil(t, vec)
	})

	t.Run("provider 返回维度不符的向量", func(t *testing.T) {
		mgr := New(&wrongDimProvider{}, embeddingConfig(4))

		vec, err := mgr.Encode(ctx, "文本")
		require.Error(t, err, "维度不符的向量必须报错，不能放行")
		assert.Nil(t, vec, "维度不符时不得返回向量")
		assert.Contains(t, err.Error(), "维度",
			"错误信息应说明是维度问题，实际: %v", err)
	})

	t.Run("provider 为 nil 不得 panic", func(t *testing.T) {
		mgr := New(nil, embeddingConfig(4))

		require.NotPanics(t, func() {
			_, err := mgr.Encode(ctx, "文本")
			assert.Error(t, err, "没有 provider 时必须报错，不能 panic")
		})
	})

	t.Run("批量生成失败必须返回错误", func(t *testing.T) {
		cause := errors.New("bad response from embedding provider")
		provider := &errProvider{err: cause}
		mgr := New(provider, embeddingConfig(4))

		results, err := mgr.EncodeBatch(ctx, []string{"a", "b"})
		require.Error(t, err, "批量生成失败必须返回错误")
		assert.Nil(t, results, "批量失败时不得返回部分结果")
		assert.ErrorIs(t, err, cause, "批量错误必须包裹原始原因")
	})
}

// TestEmbeddingCacheReturnsTheSameVectorForTheSameText 验证缓存语义：
// 同一文本 → 同一向量（且 provider 只被调用一次）；
// 不同文本 → 不撞车。
func TestEmbeddingCacheReturnsTheSameVectorForTheSameText(t *testing.T) {
	ctx := context.Background()

	t.Run("同一文本命中缓存：provider 只调用一次", func(t *testing.T) {
		provider := &countingProvider{}
		mgr := New(provider, embeddingConfig(4))

		first, err := mgr.Encode(ctx, "完全相同的文本")
		require.NoError(t, err)
		require.Len(t, first, 4)

		second, err := mgr.Encode(ctx, "完全相同的文本")
		require.NoError(t, err)

		assert.Equal(t, provider.callCount(), 1,
			"相同文本第二次请求应命中缓存，provider 不应再被调用")
		assert.Equal(t, first, second, "同一文本必须映射到同一个向量")

		stats := mgr.Stats()
		assert.Equal(t, int64(1), stats["cache_hits"], "应统计到 1 次缓存命中")
		assert.Equal(t, int64(1), stats["cache_misses"], "应统计到 1 次缓存未命中")
	})

	t.Run("不同文本不撞车", func(t *testing.T) {
		provider := &countingProvider{}
		mgr := New(provider, embeddingConfig(4))

		vecA, err := mgr.Encode(ctx, "文本甲")
		require.NoError(t, err)
		vecB, err := mgr.Encode(ctx, "文本乙")
		require.NoError(t, err)

		assert.Equal(t, provider.callCount(), 2, "不同文本必须各自调用 provider")
		assert.NotEqual(t, vecA, vecB, "不同文本不应得到同一个向量")

		// 缓存里也必须各自占一个条目。
		assert.Equal(t, 2, mgr.Stats()["cache_size"], "不同文本应占两个缓存条目")
	})

	t.Run("缓存返回的向量不被后续调用改写", func(t *testing.T) {
		// provider 复用同一个缓冲区 —— 这是真实 SDK 客户端的常见行为。
		provider := &reuseBufProvider{}
		mgr := New(provider, embeddingConfig(4))

		first, err := mgr.Encode(ctx, "aaa")
		require.NoError(t, err)
		firstCopy := make([]float32, len(first))
		copy(firstCopy, first)

		second, err := mgr.Encode(ctx, "bbbb")
		require.NoError(t, err)

		assert.Equal(t, firstCopy, first,
			"第一次拿到的向量不应被后续调用改写（否则已写入向量池的向量会被悄悄换掉）")
		assert.NotEqual(t, first, second, "不同文本不应撞车")
	})

	t.Run("关闭缓存时向量仍然确定", func(t *testing.T) {
		provider := &countingProvider{}
		cfg := embeddingConfig(4)
		cfg.EnableCache = false
		mgr := New(provider, cfg)

		first, err := mgr.Encode(ctx, "确定性文本")
		require.NoError(t, err)
		second, err := mgr.Encode(ctx, "确定性文本")
		require.NoError(t, err)

		assert.Equal(t, provider.callCount(), 2, "关闭缓存时每次都应调用 provider")
		assert.Equal(t, first, second, "无缓存时向量仍应是确定的")
	})

	t.Run("并发请求同一文本不会污染缓存", func(t *testing.T) {
		provider := &countingProvider{}
		mgr := New(provider, embeddingConfig(4))

		const goroutines = 16
		var wg sync.WaitGroup
		results := make([][]float32, goroutines)
		errs := make([]error, goroutines)
		for i := 0; i < goroutines; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i], errs[i] = mgr.Encode(ctx, "并发同一文本")
			}(i)
		}
		wg.Wait()

		for i := range results {
			require.NoError(t, errs[i])
			assert.Equal(t, results[0], results[i],
				"并发请求同一文本必须得到同一个向量（第 %d 个不一致）", i)
		}
		// 向量不应含 NaN/Inf（缓存里的坏数据会一直传染下去）。
		for _, v := range results[0] {
			assert.False(t, math.IsNaN(float64(v)), "向量不应含 NaN")
			assert.False(t, math.IsInf(float64(v), 0), "向量不应含 Inf")
		}
	})
}

// emptyProvider 是「返回空结果」的嵌入 provider 假件。
type emptyProvider struct{}

func (p *emptyProvider) Embed(texts []string) ([][]float32, error) {
	return [][]float32{}, nil
}

// embeddingConfig 构造一个维度为 dimension 的嵌入配置（开启缓存）。
func embeddingConfig(dimension int) config.AMemorixEmbeddingConfig {
	cfg := config.DefaultAMemorixConfig().Embedding
	cfg.Dimension = dimension
	cfg.EnableCache = true
	return cfg
}
