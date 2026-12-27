package kernel

// 记忆内核的导出/导入往返保真与原子性回归测试（kernel.go / store.go）。
//
// 覆盖两个曾经真实存在的缺陷：
//   - 导入是「逐条写入」，第 N 条失败时前面 N-1 条**已经落库**，
//     调用方却拿到一个 error —— 目标库变成「一半新一半旧」的混合状态；
//   - 导入包里的 metadata 若不是合法 JSON，下游解析失败会丢掉整个 metadata，
//     包括 visibility_scope（守嘴机制的落库字段）——
//     于是这条记忆的可见域被静默改写。

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/memory/store"
	"github.com/maibot/maibot/internal/visibility"
)

// TestKernelExportImportRoundTripReproducesParagraphs 验证
// ExportBundle → ImportBundle 到一个全新内核后，段落被**精确复现**：
// 条数、内容、以及可见域（scope）元数据完全一致。
//
// 这里刻意覆盖三种可见域（public / session / private）与软删除段落：
// 导出/导入是「备份→恢复」链路，任何一条记忆的内容或可见域发生变化，
// 都意味着恢复出来的记忆和备份时的不一样 —— 而记忆的可见域错了，
// 等于把私聊内容放到了群场合（守嘴机制失效）。
func TestKernelExportImportRoundTripReproducesParagraphs(t *testing.T) {
	ctx := context.Background()
	src := newTempKernel(t)

	// 三种可见域各一条 + 一条会被软删除的。
	records := []contracts.MemoryRecord{
		{
			SessionID: "group-1", Platform: "test", UserID: "u1",
			Content: "公开的记忆 alpha", Role: "user", Timestamp: time.Now(),
			Metadata: map[string]any{"visibility_scope": string(visibility.ScopePublic)},
		},
		{
			SessionID: "group-1", Platform: "test", UserID: "u1",
			Content: "本群的记忆 beta", Role: "user", Timestamp: time.Now(),
			Metadata: map[string]any{"visibility_scope": string(visibility.ScopeSession)},
		},
		{
			SessionID: "dm-alice", Platform: "test", UserID: "u-alice",
			Content: "私聊的记忆 gamma", Role: "user", Timestamp: time.Now(),
			Metadata: map[string]any{"visibility_scope": string(visibility.ScopePrivate)},
		},
		{
			SessionID: "group-1", Platform: "test", UserID: "u1",
			Content: "将被删除的记忆 delta", Role: "user", Timestamp: time.Now(),
			Metadata: map[string]any{"visibility_scope": string(visibility.ScopeSession)},
		},
	}
	require.NoError(t, src.Ingest(ctx, records))

	// 软删除最后一条：导出必须把它也带上（否则备份不完整）。
	paragraphs, total, err := src.ListParagraphs(0, 100)
	require.NoError(t, err)
	require.Equal(t, int64(4), total)

	var deletedHash string
	for _, p := range paragraphs {
		if p.Content == "将被删除的记忆 delta" {
			deletedHash = p.Hash
		}
	}
	require.NotEmpty(t, deletedHash, "应能找到待删除的段落")
	require.NoError(t, src.DeleteParagraph(deletedHash))

	// 导出。
	data, err := src.ExportBundle()
	require.NoError(t, err)
	require.NotEmpty(t, data)

	// 导入到一个**全新**的内核。
	dst := newTempKernel(t)
	require.NoError(t, dst.ImportBundle(ctx, data))

	// 逐条核对：条数 + 内容 + scope 元数据。
	srcAll, err := src.metadata.AllParagraphsForExport()
	require.NoError(t, err)
	dstAll, err := dst.metadata.AllParagraphsForExport()
	require.NoError(t, err)

	require.Len(t, dstAll, len(srcAll),
		"导入后的段落条数应与源库一致（软删除的也要复现）")
	assert.Equal(t, len(srcAll), 4, "源库应有 4 条（含 1 条软删除）")

	// 按内容建索引，逐条核对。
	dstByContent := make(map[string]store.Paragraph, len(dstAll))
	for _, p := range dstAll {
		dstByContent[p.Content] = p
	}

	for _, want := range records {
		got, ok := dstByContent[want.Content]
		require.True(t, ok, "导入后应复现段落 %q", want.Content)
		assert.Equal(t, want.Content, got.Content, "内容应一致")
		assert.NotEmpty(t, got.Hash, "hash 应保留")

		// scope 元数据必须原样保留 ——
		// 它决定这条记忆在群聊/私聊里能不能被引用（守嘴机制）。
		gotScope := visibility.ParseScope(
			getStringFromMetadata(got.Metadata, "visibility_scope"),
			visibility.ScopeSession,
		)
		wantScope := visibility.ParseScope(
			getStringFromMetadataMust(want.Metadata, "visibility_scope"),
			visibility.ScopeSession,
		)
		assert.Equal(t, wantScope, gotScope,
			"段落 %q 的可见域应原样保留", want.Content)
	}

	// 软删除的段落导入后仍是软删除（不能复活）。
	deleted, ok := dstByContent["将被删除的记忆 delta"]
	require.True(t, ok, "软删除的段落也应被导出并导入")
	assert.Equal(t, 1, deleted.IsDeleted, "软删除状态应保留（不能复活）")

	// 活跃列表里只应有 3 条。
	active, activeTotal, err := dst.ListParagraphs(0, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(3), activeTotal, "导入后活跃段落应为 3 条")
	assert.Len(t, active, 3)

	// 重复导入同一个包：幂等，不产生重复行。
	require.NoError(t, dst.ImportBundle(ctx, data))
	againAll, err := dst.metadata.AllParagraphsForExport()
	require.NoError(t, err)
	assert.Len(t, againAll, 4, "重复导入不应产生重复行")
}

// TestKernelImportBundleCorruptLeavesTargetIntact 验证损坏的导入包
// **不会**在目标库里留下半截数据：
//   - 必须返回错误；
//   - 目标库原有的数据必须完好无损；
//   - 导入包里「在出错之前」的那些段落也不能被写进去（不能部分导入）。
func TestKernelImportBundleCorruptLeavesTargetIntact(t *testing.T) {
	ctx := context.Background()
	target := newTempKernel(t)

	// 目标库先有一条**原有**数据，用来验证它没被破坏。
	require.NoError(t, target.Ingest(ctx, []contracts.MemoryRecord{{
		SessionID: "group-1", Platform: "test", UserID: "u1",
		Content: "目标库原有的记忆", Role: "user", Timestamp: time.Now(),
		Metadata: map[string]any{"visibility_scope": string(visibility.ScopeSession)},
	}}))
	before, err := target.metadata.AllParagraphsForExport()
	require.NoError(t, err)
	require.Len(t, before, 1)

	// 构造一个「中途会失败」的导入包：
	// 用 SQLite 触发器让指定 hash 的插入直接失败（模拟写入故障）。
	require.NoError(t, target.metadata.DB().Exec(`CREATE TRIGGER IF NOT EXISTS fail_on_badhash
		BEFORE INSERT ON paragraphs WHEN NEW.hash = 'badhash'
		BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END;`).Error,
		"创建故障注入触发器失败")
	t.Cleanup(func() {
		_ = target.metadata.DB().Exec("DROP TRIGGER IF EXISTS fail_on_badhash").Error
	})

	tests := []struct {
		name string
		// build 构造导入包内容。
		build func() []byte
	}{
		{
			name: "写入中途失败（前面几条不该留下）",
			build: func() []byte {
				bundle := map[string]any{
					"version": 1,
					"paragraphs": []store.Paragraph{
						{Hash: "good1", Content: "导入的第一条", Metadata: `{"visibility_scope":"session"}`},
						{Hash: "good2", Content: "导入的第二条", Metadata: `{"visibility_scope":"session"}`},
						{Hash: "badhash", Content: "导入的第三条（会失败）", Metadata: `{"visibility_scope":"session"}`},
						{Hash: "good3", Content: "导入的第四条", Metadata: `{"visibility_scope":"session"}`},
					},
				}
				data, _ := json.Marshal(bundle)
				return data
			},
		},
		{
			name: "JSON 语法错误",
			build: func() []byte {
				return []byte(`{"version": 1, "paragraphs": [`)
			},
		},
		{
			name: "截断的包",
			build: func() []byte {
				return []byte(`{"version":1,"paragraphs":[{"hash":"a","content":"x"`)
			},
		},
		{
			name: "段落缺少 hash",
			build: func() []byte {
				bundle := map[string]any{
					"version":    1,
					"paragraphs": []store.Paragraph{{Hash: "", Content: "没有 hash 的段落"}},
				}
				data, _ := json.Marshal(bundle)
				return data
			},
		},
		{
			name: "metadata 不是合法 JSON",
			build: func() []byte {
				bundle := map[string]any{
					"version": 1,
					"paragraphs": []store.Paragraph{
						{Hash: "ok", Content: "正常的一条", Metadata: `{"visibility_scope":"session"}`},
						{Hash: "badmeta", Content: "metadata 坏了的一条", Metadata: `{not json`},
					},
				}
				data, _ := json.Marshal(bundle)
				return data
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := target.ImportBundle(ctx, tt.build())
			require.Error(t, err, "损坏的导入包必须返回错误")

			// 目标库必须与导入前**完全一致**：
			// 既没有原有的数据被破坏，也没有导入包里的半截数据被留下。
			after, err := target.metadata.AllParagraphsForExport()
			require.NoError(t, err)
			require.Len(t, after, len(before),
				"导入失败后目标库的段落数应与导入前一致（不应有部分导入）")

			for _, b := range before {
				var found bool
				for _, a := range after {
					if a.Hash == b.Hash {
						found = true
						assert.Equal(t, b.Content, a.Content, "原有段落内容不应被改动")
						assert.Equal(t, b.Metadata, a.Metadata, "原有段落 metadata 不应被改动")
						break
					}
				}
				require.True(t, found, "原有段落 %q 不应丢失", b.Hash)
			}
		})
	}
}
