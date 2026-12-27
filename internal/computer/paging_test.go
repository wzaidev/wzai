// 本文件覆盖两件新东西：
//
//   - TestReadFilePagingAndPerRegionDedup：read_file 的 offset/limit 分页，
//     以及**去重按区间**（同一文件的不同区间互不干扰 ✓）；
//   - TestSearchFilesContextReturnsBoundedContextLines：search_files 的 context 上下文行，
//     以及上下文行数**有上限** ✓。
package computer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReadFilePagingAndPerRegionDedup 验证分段读取与去重的共存：
//
//   - offset/limit 只返回指定区间 ✓；
//   - **另一个区间**再读 ⇒ 不是重复 ⇒ 给全文 ✓✓；
//   - **同一个区间**再读 ⇒ 摘要 ✓✓（去重键 = 路径 + 区间 ✓）；
//   - 分段读完整篇 ⇒ 才允许整篇覆盖（写入基线 ✓）。
func TestReadFilePagingAndPerRegionDedup(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, writeTool := newFileTools(t, service)

	// 造一个 10 行的文件 ✓。
	content := ""
	for line := 1; line <= 10; line++ {
		content += fmt.Sprintf("line%02d\n", line)
	}
	target := filepath.Join(service.Workspace(), "paged.txt")
	require.NoError(t, os.WriteFile(target, []byte(content), 0o644))

	// ① 按区间读 ⇒ 只给那一段 ✓。
	raw, err := readTool.Execute(context.Background(), map[string]any{
		"path": "paged.txt", "offset": 3, "limit": 2,
	})
	require.NoError(t, err)
	payload, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "line03\nline04", payload["content"], "应只返回指定区间")
	assert.Equal(t, 11, payload["total_lines"], "应报告总行数")
	assert.Equal(t, 3, payload["offset"])

	// ①b 只读了**一部分** ⇒ 不许整篇覆盖 ✓（写入基线要整篇都读过才有 ✓）。
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path": "paged.txt", "content": "too early\n",
	})
	require.Error(t, err, "只读了部分内容时不应允许覆盖写")
	// 文案要**可执行** ✓：模型看到“读一遍”会以为一次就够 ✗ ⇒ 必须说清要分段读完 ✓✓，
	// 并让它知道已读到哪、还差多少 ✓✓。
	assert.Contains(t, err.Error(), "分段读完整个文件", "应明确告诉模型要分段读完整个文件")
	assert.Contains(t, err.Error(), "已覆盖", "应说明已覆盖到哪")
	assert.Contains(t, err.Error(), "还差", "应说明还差多少")

	// ② **另一个区间** ⇒ 不是重复 ⇒ 给全文 ✓✓。
	raw, err = readTool.Execute(context.Background(), map[string]any{
		"path": "paged.txt", "offset": 8, "limit": 2,
	})
	require.NoError(t, err, "不同区间不应被判成重复读取")
	payload, ok = raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "line08\nline09", payload["content"], "不同区间应各自拿到正文")

	// ③ **同一个区间**再读 ⇒ 摘要 ✓✓（去重按区间 ✓）。
	raw, err = readTool.Execute(context.Background(), map[string]any{
		"path": "paged.txt", "offset": 3, "limit": 2,
	})
	require.NoError(t, err, "同一区间重复读应回摘要而不是报错")
	payload, ok = raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "unchanged", payload["status"], "同一区间重复读应回摘要")
	assert.NotContains(t, payload, "content", "摘要不应有正文")

	// ③b limit 有硬上限 ✓（Hermes 同款 max 2000 ✓）⇒ 超了按上限算 ✓。
	raw, err = readTool.Execute(context.Background(), map[string]any{
		"path": "paged.txt", "offset": 1, "limit": 999999,
	})
	require.NoError(t, err)
	payload, ok = raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, readMaxLimit, payload["limit"], "limit 应被压到硬上限")

	// ③c 字符预算 ⇒ 裁到**最后一行完整行** ✓（Hermes 同款 ✓），并给续读位置 ✓。
	big := ""
	for line := 1; line <= 3000; line++ {
		big += strings.Repeat("x", 59) + "\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(service.Workspace(), "big.txt"), []byte(big), 0o644))
	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "big.txt"})
	require.NoError(t, err)
	payload, ok = raw.(map[string]any)
	require.True(t, ok)
	trimmed, _ := payload["content"].(string)
	assert.LessOrEqual(t, len(trimmed), readMaxChars, "内容应受字符预算约束")
	// 预算要**真的被用起来** ✓（不是只设了个上限就还回去 ✗）：
	// 钉的是“用满了预算”这件事 ✓✓，不是某个具体数值 ✓（免得正当调参就假红 ✗）。
	assert.Greater(t, len(trimmed), readMaxChars*9/10, "内容应当把字符预算用满（说明预算真的在裁剪）")
	for _, line := range strings.Split(trimmed, "\n") {
		assert.Len(t, line, 59, "每行都应是完整行（不能截在半行上）")
	}
	next, ok := payload["next_offset"].(int)
	require.True(t, ok, "应给出续读位置")
	keptLines := strings.Count(trimmed, "\n") + 1
	assert.Equal(t, keptLines+1, next, "续读位置应正好接在最后一行之后")

	// ③d 单行上限 ✓（Hermes 的 DEFAULT_MAX_LINE_LENGTH=2000 ✓ 同款 ✓）：
	// 超长行**整行截断** ✓，标记放在**行尾** ✓（行首更值钱 ✓）。
	longLine := strings.Repeat("y", 2500)
	require.NoError(t, os.WriteFile(filepath.Join(service.Workspace(), "long.txt"), []byte(longLine+"\n"), 0o644))
	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "long.txt"})
	require.NoError(t, err)
	payload, ok = raw.(map[string]any)
	require.True(t, ok)
	longContent, _ := payload["content"].(string)
	firstLine := strings.Split(longContent, "\n")[0]
	assert.True(t, strings.HasSuffix(firstLine, lineTruncatedMarker), "截断标记应放在行尾")
	assert.Len(t, firstLine, readMaxLineLength+len(lineTruncatedMarker), "超长行应整行截断到单行上限")
	assert.Equal(t, true, payload["truncated_lines"], "应标记出有行被截断")
	// 有行被截断 ⇒ 整篇并不完整 ⇒ **不给整篇覆盖背书** ✓✓（Hermes 同款 ✓）。
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path": "long.txt", "content": "replaced\n",
	})
	require.Error(t, err, "有行被截断时不应允许覆盖写")

	// ③e 版本稳定性的判据 ✓✓（Hermes 的 stable ✓ tools/file_operations.py:550-583 ✓）：
	// 读前读后版本不一致 ⇒ 判为不稳定 ✓ ⇒ 告警“这次可能不完整，下次会重读” ✓✓。
	stablePath := filepath.Join(service.Workspace(), "stable.txt")
	require.NoError(t, os.WriteFile(stablePath, []byte("x"), 0o644))
	statBefore, err := os.Stat(stablePath)
	require.NoError(t, err)
	require.True(t, sameFileVersion(statBefore, statBefore), "同一份 stat 应判为稳定")
	shifted := statBefore.ModTime().Add(-time.Minute)
	require.NoError(t, os.Chtimes(stablePath, shifted, shifted))
	statAfter, err := os.Stat(stablePath)
	require.NoError(t, err)
	assert.False(t, sameFileVersion(statBefore, statAfter), "mtime 变了应判为不稳定")

	// ④ 分段读完整篇 ⇒ 覆盖记账合并成整篇 ✓ ⇒ 才允许整篇覆盖写 ✓。
	_, err = readTool.Execute(context.Background(), map[string]any{
		"path": "paged.txt", "offset": 1, "limit": 6,
	})
	require.NoError(t, err)
	_, err = readTool.Execute(context.Background(), map[string]any{
		"path": "paged.txt", "offset": 7, "limit": 6,
	})
	require.NoError(t, err)
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path": "paged.txt", "content": "rewritten\n",
	})
	require.NoError(t, err, "整篇读过后应允许覆盖写")
}

// TestSearchFilesContextReturnsBoundedContextLines 验证 context 上下文行：
//
//   - context=N ⇒ 命中行上下各带 N 行 ✓；
//   - 上下文行被标记出来 ✓（is_context ✓）；
//   - **上下文行数有上限** ✓（再大的 context 也被压到上限 ✓ ⇒ 不会爆上下文 ✓）。
func TestSearchFilesContextReturnsBoundedContextLines(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	_, writeTool := newFileTools(t, service)
	searchTool := searchToolOf(t, service)

	// 造一个 60 行的文件，只有第 30 行命中 ✓。
	content := ""
	for line := 1; line <= 60; line++ {
		if line == 30 {
			content += "needle here\n"
			continue
		}
		content += fmt.Sprintf("filler %02d\n", line)
	}
	_, err := writeTool.Execute(context.Background(), map[string]any{
		"path":    "ctx.txt",
		"content": content,
	})
	require.NoError(t, err)

	// ① context=3 ⇒ 命中行 + 上下各 3 行 = 7 行 ✓。
	raw, err := searchTool.Execute(context.Background(), map[string]any{
		"pattern": "needle",
		"target":  "content",
		"context": 3,
	})
	require.NoError(t, err)
	payload, ok := raw.(map[string]any)
	require.True(t, ok)
	matches, ok := payload["matches"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, matches, 7, "命中行 + 上下各 3 行 = 7 行")
	assert.Equal(t, 30, matches[0]["line"], "第一条应是命中行本身")
	assert.Equal(t, "needle here", matches[0]["content"])
	assert.NotContains(t, matches[0], "is_context", "命中行本身不是上下文行")
	for _, item := range matches[1:] {
		assert.Equal(t, true, item["is_context"], "上下文行应被标记出来")
	}
	assert.Equal(t, 27, matches[1]["line"], "上下文从命中行上方 3 行开始")
	assert.Equal(t, 33, matches[6]["line"], "上下文到命中行下方 3 行结束")

	// ② context 的上限 ✓：再大也被压到 searchMaxContext ⇒ 最多 2*20+1 行 ✓。
	raw, err = searchTool.Execute(context.Background(), map[string]any{
		"pattern": "needle",
		"target":  "content",
		"context": 1000,
	})
	require.NoError(t, err)
	payload, ok = raw.(map[string]any)
	require.True(t, ok)
	matches, ok = payload["matches"].([]map[string]any)
	require.True(t, ok)
	assert.LessOrEqual(t, len(matches), 2*searchMaxContext+1,
		"上下文行数必须有上限（最多 2*%d+1 行）", searchMaxContext)
}
