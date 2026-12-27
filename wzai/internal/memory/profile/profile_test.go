package profile

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEpisodeSegmentationByTimeGap 验证时间间隔切分。
func TestEpisodeSegmentationByTimeGap(t *testing.T) {
	now := float64(time.Now().Unix())
	paragraphs := []ParagraphRef{
		{Hash: "p1", Content: "first message", Source: "chat1", CreatedAt: now},
		{Hash: "p2", Content: "second message", Source: "chat1", CreatedAt: now + 60},
		// 间隔超过 24 小时
		{Hash: "p3", Content: "third message", Source: "chat1", CreatedAt: now + 100000},
	}

	cfg := DefaultSegmentationConfig()
	groups := GroupParagraphs(paragraphs, cfg)
	require.Len(t, groups, 2, "时间间隔超过窗口应切分为 2 组")

	// 第一组包含 p1 和 p2
	assert.Contains(t, groups[0].Paragraphs[0].Hash, "p1")
	assert.Len(t, groups[0].Paragraphs, 2)

	// 第二组包含 p3
	assert.Len(t, groups[1].Paragraphs, 1)
	assert.Equal(t, "p3", groups[1].Paragraphs[0].Hash)
}

// TestEpisodeSegmentationByCharBudget 验证字符预算切分。
func TestEpisodeSegmentationByCharBudget(t *testing.T) {
	now := float64(time.Now().Unix())
	paragraphs := []ParagraphRef{
		{Hash: "p1", Content: string(make([]byte, 3000)), Source: "chat1", CreatedAt: now},
		{Hash: "p2", Content: string(make([]byte, 3000)), Source: "chat1", CreatedAt: now + 1},
		// 超过字符预算
		{Hash: "p3", Content: "overflow", Source: "chat1", CreatedAt: now + 2},
	}

	cfg := SegmentationConfig{
		MaxParagraphsPerCall:  20,
		MaxCharsPerCall:       4000,
		SourceTimeWindowHours: 24,
	}
	groups := GroupParagraphs(paragraphs, cfg)
	// p1(3000) + p2(3000) = 6000 > 4000, 所以 p1 单独一组, p2+p3 一组
	require.GreaterOrEqual(t, len(groups), 2)
}

// TestEpisodeSegmentationByMaxParagraphs 验证段落数上限切分。
func TestEpisodeSegmentationByMaxParagraphs(t *testing.T) {
	now := float64(time.Now().Unix())
	paragraphs := make([]ParagraphRef, 5)
	for i := range paragraphs {
		paragraphs[i] = ParagraphRef{
			Hash:      "p" + string(rune('0'+i)),
			Content:   "short",
			Source:    "chat1",
			CreatedAt: now + float64(i),
		}
	}

	cfg := SegmentationConfig{
		MaxParagraphsPerCall:  2,
		MaxCharsPerCall:       6000,
		SourceTimeWindowHours: 24,
	}
	groups := GroupParagraphs(paragraphs, cfg)
	// 5 个段落，每组最多 2 个 -> 3 组
	require.Len(t, groups, 3)
	assert.Len(t, groups[0].Paragraphs, 2)
	assert.Len(t, groups[1].Paragraphs, 2)
	assert.Len(t, groups[2].Paragraphs, 1)
}

// TestEpisodeSegmentationBySource 验证按 source 分组。
func TestEpisodeSegmentationBySource(t *testing.T) {
	now := float64(time.Now().Unix())
	paragraphs := []ParagraphRef{
		{Hash: "p1", Content: "msg from chat1", Source: "chat1", CreatedAt: now},
		{Hash: "p2", Content: "msg from chat2", Source: "chat2", CreatedAt: now},
	}

	groups := GroupParagraphs(paragraphs, DefaultSegmentationConfig())
	require.Len(t, groups, 2)
}

// TestEpisodeSegmentationEmpty 验证空输入。
func TestEpisodeSegmentationEmpty(t *testing.T) {
	groups := GroupParagraphs(nil, DefaultSegmentationConfig())
	assert.Empty(t, groups)
}

// TestSegmentByTimeAndBudget 验证规则切分生成 EpisodeDraft。
func TestSegmentByTimeAndBudget(t *testing.T) {
	now := float64(time.Now().Unix())
	paragraphs := []ParagraphRef{
		{Hash: "p1", Content: "alice and bob discussed the project", Source: "chat1", CreatedAt: now, Participants: []string{"Alice", "Bob"}},
		{Hash: "p2", Content: "they agreed on the timeline", Source: "chat1", CreatedAt: now + 60, Participants: []string{"Alice"}},
	}

	episodes := SegmentByTimeAndBudget(paragraphs, DefaultSegmentationConfig())
	require.Len(t, episodes, 1)
	assert.NotEmpty(t, episodes[0].Title)
	assert.NotEmpty(t, episodes[0].Summary)
	assert.Contains(t, episodes[0].Participants, "Alice")
	assert.Contains(t, episodes[0].Participants, "Bob")
	assert.Len(t, episodes[0].ParagraphHashes, 2)
}

// TestBuildProfileText 验证结构化画像文本构建。
func TestBuildProfileText(t *testing.T) {
	sections := []ProfileSection{
		{Title: "身份设定", Items: []string{"- 名字是Alice"}},
		{Title: "稳定了解", Items: []string{"- 喜欢编程", "- 擅长Go"}},
	}
	text := BuildProfileText("person1", "Alice", []string{"小A"}, sections)

	assert.Contains(t, text, "# 人物画像")
	assert.Contains(t, text, "人物ID: person1")
	assert.Contains(t, text, "主称呼: Alice")
	assert.Contains(t, text, "别名: 小A")
	assert.Contains(t, text, "## 身份设定")
	assert.Contains(t, text, "- 名字是Alice")
	assert.Contains(t, text, "## 稳定了解")
	assert.Contains(t, text, "- 喜欢编程")
}

// TestAggregateProfile 验证证据聚合。
func TestAggregateProfile(t *testing.T) {
	evidence := []ProfileEvidence{
		{Content: "名字是Alice", EvidenceType: "identity"},
		{Content: "和Bob是朋友", EvidenceType: "relationship"},
		{Content: "喜欢编程", EvidenceType: "fact"},
		{Content: "喜欢编程", EvidenceType: "fact"}, // 重复
		{Content: "偏好简洁回复", EvidenceType: "preference"},
		{Content: "昨天聊了项目", EvidenceType: "recent"},
		{Content: "可能住在北京", EvidenceType: "uncertain"},
	}

	sections := AggregateProfile(evidence)
	require.NotEmpty(t, sections)

	// 稳定了解应去重
	var stableSection *ProfileSection
	for i := range sections {
		if sections[i].Title == "稳定了解" {
			stableSection = &sections[i]
		}
	}
	require.NotNil(t, stableSection)
	assert.Len(t, stableSection.Items, 1) // 去重后只剩一条
}

// TestDedupeStrings 验证去重与裁剪。
func TestDedupeStrings(t *testing.T) {
	values := []string{"a", "a", "b", "c", "d", "e"}
	result := dedupeStrings(values, 3)
	assert.Len(t, result, 3)
	assert.Contains(t, result, "- a")
	assert.Contains(t, result, "- b")
	assert.Contains(t, result, "- c")
}

// TestDedupeStringsStripPrefix 验证去除多余前缀。
func TestDedupeStringsStripPrefix(t *testing.T) {
	values := []string{"-- test", "- item"}
	result := dedupeStrings(values, 10)
	require.Len(t, result, 2)
	assert.Equal(t, "- test", result[0])
	assert.Equal(t, "- item", result[1])
}

// TestEpisodeSegmentationTimeOrdering 验证段落按时间排序。
func TestEpisodeSegmentationTimeOrdering(t *testing.T) {
	now := float64(time.Now().Unix())
	paragraphs := []ParagraphRef{
		{Hash: "late", Content: "later", Source: "chat1", CreatedAt: now + 100},
		{Hash: "early", Content: "earlier", Source: "chat1", CreatedAt: now},
		{Hash: "mid", Content: "middle", Source: "chat1", CreatedAt: now + 50},
	}

	groups := GroupParagraphs(paragraphs, DefaultSegmentationConfig())
	require.Len(t, groups, 1)
	// 应按时间排序
	assert.Equal(t, "early", groups[0].Paragraphs[0].Hash)
	assert.Equal(t, "mid", groups[0].Paragraphs[1].Hash)
	assert.Equal(t, "late", groups[0].Paragraphs[2].Hash)
}
