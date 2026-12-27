package kernel

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/visibility"
)

// 静态检查：Kernel 实现了 contracts.MemoryStore。
var _ contracts.MemoryStore = (*Kernel)(nil)

// newTestKernel 创建一个临时目录的记忆内核。
func newTestKernel(t *testing.T) *Kernel {
	t.Helper()
	// 每个测试使用独立的临时目录，避免并发运行时互相污染
	tmpDir := t.TempDir()
	cfg := config.DefaultAMemorixConfig()
	cfg.Storage.DataDir = tmpDir
	cfg.Embedding.Dimension = 4
	cfg.Threshold.MinThreshold = 0.0
	cfg.Threshold.MaxThreshold = 1.0
	cfg.Advanced.EnableAutoSave = false

	k, err := Open(cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		k.Close()
	})
	return k
}

// TestKernelIngestAndSearch 验证写入与检索基本流程。
func TestKernelIngestAndSearch(t *testing.T) {
	k := newTestKernel(t)
	ctx := context.Background()

	records := []contracts.MemoryRecord{
		{
			SessionID: "s1",
			Platform:  "test",
			UserID:    "user1",
			Content:   "hello world programming",
			Role:      "user",
			Timestamp: time.Now(),
		},
		{
			SessionID: "s1",
			Platform:  "test",
			UserID:    "user1",
			Content:   "machine learning model training",
			Role:      "user",
			Timestamp: time.Now(),
		},
	}

	err := k.Ingest(ctx, records)
	require.NoError(t, err)

	// 检索（无向量时依赖 FTS）
	//
	// 守嘴：记忆按可见域过滤，需要带上“当前发言场合”才能取回
	// session 可见域的内容（本次是 s1 会话）。
	hits, err := k.Search(ctx, "machine learning", 5, map[string]any{
		AudienceOptKey: visibility.Audience{SessionID: "s1"},
	})
	require.NoError(t, err)
	assert.NotEmpty(t, hits)

	// 验证命中内容
	found := false
	for _, h := range hits {
		if h.Content == "machine learning model training" {
			found = true
		}
	}
	assert.True(t, found, "应能检索到包含查询词的段落")
}

// TestKernelStats 验证统计信息。
func TestKernelStats(t *testing.T) {
	k := newTestKernel(t)
	ctx := context.Background()

	err := k.Ingest(ctx, []contracts.MemoryRecord{
		{SessionID: "s1", Platform: "test", Content: "test content", Timestamp: time.Now()},
	})
	require.NoError(t, err)

	stats, err := k.Stats(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats["paragraphs"])
	assert.NotNil(t, stats["fts_mode"])
}

// TestKernelListAndDelete 验证段落列表与删除。
func TestKernelListAndDelete(t *testing.T) {
	k := newTestKernel(t)
	ctx := context.Background()

	err := k.Ingest(ctx, []contracts.MemoryRecord{
		{SessionID: "s1", Platform: "test", Content: "first paragraph", Timestamp: time.Now()},
		{SessionID: "s1", Platform: "test", Content: "second paragraph", Timestamp: time.Now()},
	})
	require.NoError(t, err)

	paragraphs, total, err := k.ListParagraphs(0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Len(t, paragraphs, 2)

	// 删除第一条
	err = k.DeleteParagraph(paragraphs[0].Hash)
	require.NoError(t, err)

	paragraphs, total, err = k.ListParagraphs(0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
}

// TestKernelExportImport 验证导出与导入。
func TestKernelExportImport(t *testing.T) {
	k := newTestKernel(t)
	ctx := context.Background()

	err := k.Ingest(ctx, []contracts.MemoryRecord{
		{SessionID: "s1", Platform: "test", Content: "export test content", Timestamp: time.Now()},
	})
	require.NoError(t, err)

	data, err := k.ExportBundle()
	require.NoError(t, err)
	assert.NotEmpty(t, data)

	// 创建新内核并导入（独立临时目录）
	tmpDir2 := t.TempDir()

	cfg2 := config.DefaultAMemorixConfig()
	cfg2.Storage.DataDir = tmpDir2
	cfg2.Embedding.Dimension = 4
	cfg2.Advanced.EnableAutoSave = false

	k2, err := Open(cfg2, nil)
	require.NoError(t, err)
	defer k2.Close()

	err = k2.ImportBundle(ctx, data)
	require.NoError(t, err)

	paragraphs, total, err := k2.ListParagraphs(0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	assert.Len(t, paragraphs, 1)
	assert.Contains(t, paragraphs[0].Content, "export test content")
}

// TestKernelStartStop 验证生命周期。
func TestKernelStartStop(t *testing.T) {
	k := newTestKernel(t)
	ctx := context.Background()

	require.NoError(t, k.Start(ctx))
	assert.True(t, k.IsReady())

	require.NoError(t, k.Stop(ctx))
	assert.False(t, k.IsReady())
}

// TestKernelEmptyIngest 验证空写入不报错。
func TestKernelEmptyIngest(t *testing.T) {
	k := newTestKernel(t)
	ctx := context.Background()

	err := k.Ingest(ctx, nil)
	require.NoError(t, err)

	err = k.Ingest(ctx, []contracts.MemoryRecord{})
	require.NoError(t, err)
}

// TestKernelEmptySearch 验证空查询。
func TestKernelEmptySearch(t *testing.T) {
	k := newTestKernel(t)
	ctx := context.Background()

	hits, err := k.Search(ctx, "nonexistent query terms", 5, nil)
	require.NoError(t, err)
	// 无数据时返回空
	assert.Empty(t, hits)
}
