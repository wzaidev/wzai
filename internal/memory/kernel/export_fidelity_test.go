package kernel

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/memory/store"
)

// newTempKernel 在独立临时目录上创建一个记忆内核。
func newTempKernel(t *testing.T) *Kernel {
	t.Helper()
	cfg := config.DefaultAMemorixConfig()
	cfg.Storage.DataDir = t.TempDir()
	cfg.Embedding.Dimension = 4
	cfg.Threshold.MinThreshold = 0.0
	cfg.Threshold.MaxThreshold = 1.0
	cfg.Advanced.EnableAutoSave = false

	k, err := Open(cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = k.Close()
	})
	return k
}

// TestKernelExportImportRoundTripFidelity 验证导出→导入的往返保真：
//   - 软删除的段落必须一起导出，且导入后仍然是软删除状态（不能复活）；
//   - deleted_at / created_at / metadata JSON 必须原样保留；
//   - 重复导入同一个包**不会**产生重复行。
func TestKernelExportImportRoundTripFidelity(t *testing.T) {
	ctx := context.Background()
	k := newTempKernel(t)

	// 写入三条记忆
	require.NoError(t, k.Ingest(ctx, []contracts.MemoryRecord{
		{SessionID: "s1", Platform: "test", UserID: "u1", Content: "第一条记忆内容", Role: "user", Timestamp: time.Now()},
		{SessionID: "s1", Platform: "test", UserID: "u1", Content: "第二条记忆内容", Role: "user", Timestamp: time.Now()},
		{SessionID: "s1", Platform: "test", UserID: "u1", Content: "第三条将被删除的记忆", Role: "user", Timestamp: time.Now()},
	}))

	// 软删除第三条
	paragraphs, total, err := k.ListParagraphs(0, 10)
	require.NoError(t, err)
	require.Equal(t, int64(3), total)
	require.Len(t, paragraphs, 3)

	var deletedHash string
	for _, p := range paragraphs {
		if p.Content == "第三条将被删除的记忆" {
			deletedHash = p.Hash
		}
	}
	require.NotEmpty(t, deletedHash, "应能找到待删除的段落")
	require.NoError(t, k.DeleteParagraph(deletedHash))

	// 导出
	data, err := k.ExportBundle()
	require.NoError(t, err)
	require.NotEmpty(t, data)

	// 导出必须包含软删除的段落
	srcAll, err := k.metadata.AllParagraphsForExport()
	require.NoError(t, err)
	assert.Len(t, srcAll, 3, "导出应包含全部 3 条（含软删除）")

	// 导入到一个全新的内核
	k2 := newTempKernel(t)
	require.NoError(t, k2.ImportBundle(ctx, data))

	// 导入后（含软删除）应当与源库一致
	dstAll, err := k2.metadata.AllParagraphsForExport()
	require.NoError(t, err)
	require.Len(t, dstAll, 3, "导入后应有 3 条（含软删除）")

	srcByHash := make(map[string]store.Paragraph, len(srcAll))
	for _, p := range srcAll {
		srcByHash[p.Hash] = p
	}
	for _, p := range dstAll {
		src, ok := srcByHash[p.Hash]
		require.True(t, ok, "导入后出现了源库没有的 hash: %s", p.Hash)
		assert.Equal(t, src.Content, p.Content, "内容应一致")
		assert.Equal(t, src.Source, p.Source, "来源应一致")
		assert.Equal(t, src.Metadata, p.Metadata, "metadata JSON 应原样保留")
		assert.Equal(t, src.IsDeleted, p.IsDeleted, "is_deleted 应保留")
		assert.Equal(t, src.CreatedAt, p.CreatedAt, "created_at 应保留")
		assert.Equal(t, src.UpdatedAt, p.UpdatedAt, "updated_at 应保留")
		assert.Equal(t, src.WordCount, p.WordCount, "word_count 应保留")

		if src.DeletedAt == nil {
			assert.Nil(t, p.DeletedAt, "deleted_at 应同为 nil")
		} else {
			require.NotNil(t, p.DeletedAt, "deleted_at 不应丢失")
			assert.Equal(t, *src.DeletedAt, *p.DeletedAt, "deleted_at 时间戳应一致")
		}
	}

	// 软删除的段落导入后仍是软删除（活跃列表里不应出现）
	active, activeTotal, err := k2.ListParagraphs(0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), activeTotal, "导入后活跃段落应为 2 条")
	for _, p := range active {
		assert.NotEqual(t, deletedHash, p.Hash, "软删除的段落不应在导入后复活")
	}

	// 重复导入同一个包：幂等，不产生重复行
	require.NoError(t, k2.ImportBundle(ctx, data))
	againAll, err := k2.metadata.AllParagraphsForExport()
	require.NoError(t, err)
	assert.Len(t, againAll, 3, "重复导入不应产生重复行")

	againActive, againTotal, err := k2.ListParagraphs(0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), againTotal, "重复导入后活跃段落数应不变")
	assert.Len(t, againActive, 2)
}

// TestKernelImportBundleInvalidData 验证损坏的导入包会返回错误，
// 而不是被静默吞掉。
func TestKernelImportBundleInvalidData(t *testing.T) {
	ctx := context.Background()
	k := newTempKernel(t)

	err := k.ImportBundle(ctx, []byte("{not valid json"))
	require.Error(t, err, "损坏的导入包应返回错误")
}
