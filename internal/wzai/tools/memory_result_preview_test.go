package tools

// 本文件钉住 Python 版 memory_result_preview.py 的移植行为：
//   1. 超长 query_memory 结果 ⇒ 首次只返回缩短预览（≤2800 字），完整原文进
//      ToolResultStore，并提示用 read_tool_result 按需读取；每条命中都有预算，
//      不会被首条长记忆挤掉；
//   2. 未超限逐字不变、不落暂存；notice 前缀计入上限；无暂存时不截断。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/visibility"
)

// previewFakeStore 是 ToolResultStore 的内存测试桩。
type previewFakeStore struct {
	saved  []savedToolResult
	nextID int
}

type savedToolResult struct {
	sessionID string
	toolName  string
	content   string
}

func (s *previewFakeStore) Save(sessionID, toolName, content string) string {
	s.nextID++
	id := fmt.Sprintf("r%d", s.nextID)
	s.saved = append(s.saved, savedToolResult{sessionID: sessionID, toolName: toolName, content: content})
	return id
}

func (s *previewFakeStore) Get(sessionID, resultID string) (StoredToolResult, bool) {
	for i := len(s.saved) - 1; i >= 0; i-- {
		item := s.saved[i]
		if item.sessionID == sessionID && fmt.Sprintf("r%d", i+1) == resultID {
			return StoredToolResult{ResultID: resultID, ToolName: item.toolName, Content: item.content}, true
		}
	}
	return StoredToolResult{}, false
}

// TestMemoryResultPreviewTruncatesPerHitAndSavesFullContent 验证超限行为。
func TestMemoryResultPreviewTruncatesPerHitAndSavesFullContent(t *testing.T) {
	hits := []MemoryHit{
		{Content: strings.Repeat("甲", 1500), Title: "一"},
		{Content: strings.Repeat("乙", 1500), Title: "二"},
		{Content: strings.Repeat("丙", 1500), Title: "三"},
	}
	result := MemorySearchResult{Success: true, Hits: hits}
	content := buildMemorySuccessContent(result, 3)
	require.Greater(t, utf8.RuneCountInString(content), MemoryResultMaxChars, "前置条件：构造的内容必须超限")

	store := &previewFakeStore{}
	preview := buildMemoryResultPreview(result, content, "sess-1", 3, "", store)

	// ① 总长度不超过上限（按字符计，不切坏多字节）。
	assert.LessOrEqual(t, utf8.RuneCountInString(preview), MemoryResultMaxChars)
	assert.Contains(t, preview, "以下为记忆片段预览，共 3 条")
	assert.Contains(t, preview, "完整原文已保存为 r1")
	assert.Contains(t, preview, `read_tool_result(result_id="r1")`)
	assert.Contains(t, preview, "keyword")
	assert.Contains(t, preview, "offset")

	// ② 每条命中都被保留（不会被第一条 1500 字吃光预算），且各自被截短。
	for i, ch := range []string{"甲", "乙", "丙"} {
		prefix := fmt.Sprintf("%d. ", i+1)
		pos := strings.Index(preview, prefix)
		require.GreaterOrEqual(t, pos, 0, "第 %d 条命中预览应存在", i+1)
		assert.Contains(t, preview[pos:], ch,
			"第 %d 条命中正文应出现在预览里", i+1)
		assert.NotContains(t, preview, strings.Repeat(ch, 1500),
			"第 %d 条命中正文不应完整出现（应被截短）", i+1)
	}
	assert.Contains(t, preview, "...", "被截短的命中应带省略号")

	// ③ 完整原文进了同会话暂存，工具名是 query_memory。
	require.Len(t, store.saved, 1)
	assert.Equal(t, "sess-1", store.saved[0].sessionID)
	assert.Equal(t, "query_memory", store.saved[0].toolName)
	assert.Equal(t, content, store.saved[0].content)

	// ④ 经真实 HandleQueryMemory 出口时同样生效：预览 + 可读回完整原文。
	ctx := &RuntimeContext{
		SessionID:       "sess-handler",
		Memory:          previewFakeMemory{result: result},
		ToolResultStore: store,
		Audience: func() (visibility.Audience, bool) {
			return visibility.Audience{}, false
		},
	}
	res := HandleQueryMemory(ctx, Invocation{ToolName: "query_memory", Arguments: map[string]any{"query": "测试", "limit": 3}})
	require.True(t, res.Success, res.ErrorMessage)
	assert.LessOrEqual(t, utf8.RuneCountInString(res.Content), MemoryResultMaxChars)
	assert.Contains(t, res.Content, "read_tool_result")
	require.Len(t, store.saved, 2)
	assert.Equal(t, content, store.saved[1].content)
}

// TestMemoryResultPreviewLeavesShortContentUntouched 验证未超限与边界口径。
func TestMemoryResultPreviewLeavesShortContentUntouched(t *testing.T) {
	result := MemorySearchResult{Success: true, Hits: []MemoryHit{{Content: "记住用户喜欢猫"}}}
	content := buildMemorySuccessContent(result, 5)
	store := &previewFakeStore{}

	got := buildMemoryResultPreview(result, content, "sess-2", 5, "", store)
	assert.Equal(t, content, got, "未超限时逐字返回")
	assert.Empty(t, store.saved, "未超限时不应写暂存")

	// notice 前缀计入总长度。
	notice := "（来自长期记忆）"
	got = buildMemoryResultPreview(result, content, "sess-2", 5, notice, store)
	assert.Equal(t, notice+"\n"+content, got)
	assert.Empty(t, store.saved)

	// 空结果 / 无命中时超限也走预览路径：header 里的条数为 0，正文仍被截到上限。
	big := strings.Repeat("长", MemoryResultMaxChars+500)
	got = buildMemoryResultPreview(MemorySearchResult{Success: true}, big, "sess-3", 5, "", store)
	assert.LessOrEqual(t, utf8.RuneCountInString(got), MemoryResultMaxChars)
	assert.Contains(t, got, "共 0 条")
	assert.Contains(t, got, "完整原文已保存为 r1")

	// 没有暂存可用时宁可不截断，也不能丢原文。
	got = buildMemoryResultPreview(result, big, "sess-4", 5, "", nil)
	assert.Equal(t, big, got)
}

// previewFakeMemory 是 MemorySearch 的测试桩，返回固定结果。
type previewFakeMemory struct {
	result MemorySearchResult
}

func (m previewFakeMemory) Search(_ context.Context, _ string, _ int, _ string, _ map[string]any) (MemorySearchResult, error) {
	return m.result, nil
}
