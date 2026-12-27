package tools

// 本文件对应 Python 版 src/maisaka/builtin_tool/memory_result_preview.py：
// 限制记忆工具首次返回的正文（避免一条长记忆挤爆工具结果），并把完整原文
// 存入同会话的 ToolResultStore，由 read_tool_result 按需分段/按关键词读取。

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// MemoryResultMaxChars 是 query_memory 首次预览的总字符上限（按 Unicode 字符计）。
const MemoryResultMaxChars = 2800

// memoryPreviewPerHitOverhead 是每条命中预览除正文外的固定开销预留
// （序号、换行等），与 Python 版 per_hit = budget // count - 16 对齐。
const memoryPreviewPerHitOverhead = 16

// buildMemoryResultPreview 构造 query_memory 的返回内容。
//
// 未超限时逐字返回；超限时把完整原文存入同会话暂存，并返回
// 「各条命中的缩短预览 + read_tool_result 读取指引」，总长度不超过上限。
// notice 非空时作为前缀并计入总上限。
func buildMemoryResultPreview(result MemorySearchResult, content, sessionID string, limit int, notice string, store ToolResultStore) string {
	fullContent := content
	if notice != "" {
		fullContent = notice + "\n" + content
	}
	if utf8.RuneCountInString(fullContent) <= MemoryResultMaxChars {
		return fullContent
	}
	if store == nil {
		// 没有暂存可用时不能把原文截掉：那会永久丢失模型拿不到的信息。
		return fullContent
	}

	resultID := store.Save(sessionID, "query_memory", fullContent)
	hitCount := len(result.Hits)
	if limit > 0 && hitCount > limit {
		hitCount = limit
	}

	header := ""
	if notice != "" {
		header += notice + "\n"
	}
	header += fmt.Sprintf(
		"以下为记忆片段预览，共 %d 条；片段被截短，不代表完整事实。\n"+
			"完整原文已保存为 %s，需要细节时调用 read_tool_result(result_id=\"%s\")，可加 keyword 查找或用 offset 分段读取。\n",
		hitCount, resultID, resultID,
	)
	budget := MemoryResultMaxChars - utf8.RuneCountInString(header)
	if budget < 0 {
		budget = 0
	}

	preview := content
	if hitCount > 0 {
		// 给每条命中分配正文预算，避免首条长记忆挤掉其余命中。
		perHit := budget/hitCount - memoryPreviewPerHitOverhead
		if perHit < 1 {
			perHit = 1
		}
		preview = formatMemoryHitsPreview(result, hitCount, perHit)
	}
	return header + truncatePreviewRunes(preview, budget)
}

// formatMemoryHitsPreview 按 Python MemorySearchResult.to_text 的口径格式化预览：
// 正文折叠换行、按 maxContentChars 截断并追加 "..."。
func formatMemoryHitsPreview(result MemorySearchResult, limit, maxContentChars int) string {
	if limit <= 0 || len(result.Hits) == 0 {
		return ""
	}
	if limit > len(result.Hits) {
		limit = len(result.Hits)
	}
	lines := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		content := strings.TrimSpace(result.Hits[i].Content)
		content = strings.ReplaceAll(content, "\n", " ")
		if maxContentChars > 0 && utf8.RuneCountInString(content) > maxContentChars {
			content = truncatePreviewRunes(content, maxContentChars) + "..."
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, content))
	}
	return strings.Join(lines, "\n")
}

// truncatePreviewRunes 按 Unicode 字符截断（不会切坏多字节字符）。
func truncatePreviewRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxRunes])
}
