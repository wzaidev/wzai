package embeddingservice

// 嵌入服务与 LRU 缓存的单元测试（embeddingservice.go）。
//
// 重点是那个**手写**的 LRU 缓存：链表 + map 的实现很容易在
// 「命中后是否刷新顺序」「淘汰的是不是最旧的那个」上出错。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLRUGetPut 验证基本的读写。
func TestLRUGetPut(t *testing.T) {
	c := newLRU(3)
	_, ok := c.get("a")
	assert.False(t, ok)

	c.put("a", []float32{1})
	v, ok := c.get("a")
	require.True(t, ok)
	assert.Equal(t, []float32{1}, v)
	assert.Len(t, c.items, 1)
}

// TestLRUEvictsOldest 验证超出容量时淘汰最旧的条目。
func TestLRUEvictsOldest(t *testing.T) {
	c := newLRU(2)
	c.put("a", []float32{1})
	c.put("b", []float32{2})
	c.put("c", []float32{3})

	assert.Len(t, c.items, 2, "缓存大小应受容量限制")
	_, okA := c.get("a")
	assert.False(t, okA, "最旧的 a 应被淘汰")
	_, okB := c.get("b")
	assert.True(t, okB, "b 应还在")
	_, okC := c.get("c")
	assert.True(t, okC, "c 应还在")
}

// TestLRUHitRefreshesOrder 验证命中会刷新顺序。
//
// 这是 LRU 的核心语义：读过的条目不该被当成「最旧」淘汰掉。
func TestLRUHitRefreshesOrder(t *testing.T) {
	c := newLRU(2)
	c.put("a", []float32{1})
	c.put("b", []float32{2})
	// 命中 a → a 变成最新。
	_, ok := c.get("a")
	require.True(t, ok)

	// 再加一条，淘汰的应该是 b（现在最旧），而不是 a。
	c.put("c", []float32{3})
	_, okA := c.get("a")
	assert.True(t, okA, "a 被访问过，不应被淘汰")
	_, okB := c.get("b")
	assert.False(t, okB, "b 才是最旧的，应被淘汰")
}

// TestLRUUpdateExistingValue 验证重复 put 更新值而不是新增条目。
func TestLRUUpdateExistingValue(t *testing.T) {
	c := newLRU(2)
	c.put("a", []float32{1})
	c.put("a", []float32{9})
	assert.Len(t, c.items, 1)
	v, ok := c.get("a")
	require.True(t, ok)
	assert.Equal(t, []float32{9}, v)
}

// TestLRUConcurrentAccess 验证并发读写安全。
func TestLRUConcurrentAccess(t *testing.T) {
	c := newLRU(64)
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 200; j++ {
				key := string(rune('a' + (i+j)%26))
				c.put(key, []float32{float32(j)})
				c.get(key)
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	assert.LessOrEqual(t, len(c.items), 64)
}

// TestEmbedTextEmptyInput 验证空输入被拒绝。
func TestEmbedTextEmptyInput(t *testing.T) {
	c := NewClient(nil, 8)
	_, err := c.EmbedText(context.Background(), "")
	assert.Error(t, err)
}

// TestEmbedTextsEmptyInput 验证空批量输入返回空结果而不是报错。
func TestEmbedTextsEmptyInput(t *testing.T) {
	c := NewClient(nil, 8)
	res, err := c.EmbedTexts(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, res)
}

// TestNewClientDefaultCacheSize 验证缓存容量有默认值。
func TestNewClientDefaultCacheSize(t *testing.T) {
	c := NewClient(nil, 0)
	require.NotNil(t, c.cache)
	assert.Equal(t, 512, c.cache.capacity)
}
