// Package profile 实现人物画像聚合与情景切分。
//
// 对应 Python 版 A_memorix/core/utils：
//   - person_profile_service.py：从图谱关系和向量证据聚合人物画像文本；
//   - episode_segmentation_service.py：LLM 主路径的情景语义切分；
//   - episode_service.py：按时间窗口 + 字符预算的分批分组；
//   - profile_text.py：结构化画像文本构建与解析。
package profile

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ParagraphRef 是参与画像/切分的段落引用。
type ParagraphRef struct {
	Hash           string
	Content        string
	Source         string
	EventTime      *float64
	EventTimeStart *float64
	EventTimeEnd   *float64
	CreatedAt      float64
	Participants   []string
}

// SegmentGroup 是一个切分分组，对应 Python 版 group_paragraphs 的输出。
type SegmentGroup struct {
	Source     string
	Paragraphs []ParagraphRef
}

// SegmentationConfig 是情景切分配置。
//
// 对应 Python 版 episode_service.py 的配置项。
type SegmentationConfig struct {
	MaxParagraphsPerCall  int     // 每批最大段落数
	MaxCharsPerCall       int     // 每批最大字符数
	SourceTimeWindowHours float64 // 时间窗口（小时）
}

// DefaultSegmentationConfig 返回默认配置。
func DefaultSegmentationConfig() SegmentationConfig {
	return SegmentationConfig{
		MaxParagraphsPerCall:  20,
		MaxCharsPerCall:       6000,
		SourceTimeWindowHours: 24,
	}
}

// GroupParagraphs 按 source + 时间窗口 + 字符预算分批。
//
// 对应 Python 版 EpisodeService.group_paragraphs：
//  1. 按 source 分组；
//  2. 每个 source 内按时间排序；
//  3. 时间连通性分段（间隔超过窗口则断开）；
//  4. 每段内按段落数和字符数上限切块。
func GroupParagraphs(paragraphs []ParagraphRef, cfg SegmentationConfig) []SegmentGroup {
	if len(paragraphs) == 0 {
		return nil
	}
	if cfg.MaxParagraphsPerCall <= 0 {
		cfg.MaxParagraphsPerCall = 20
	}
	if cfg.MaxCharsPerCall <= 0 {
		cfg.MaxCharsPerCall = 6000
	}
	if cfg.SourceTimeWindowHours <= 0 {
		cfg.SourceTimeWindowHours = 24
	}
	windowSeconds := cfg.SourceTimeWindowHours * 3600.0

	// 按 source 分组
	bySource := make(map[string][]ParagraphRef)
	for _, p := range paragraphs {
		source := strings.TrimSpace(p.Source)
		bySource[source] = append(bySource[source], p)
	}

	var groups []SegmentGroup

	for source, items := range bySource {
		// 按时间排序
		sortByTime(items)

		// 时间连通性分段
		var temporalComponents [][]ParagraphRef
		var current []ParagraphRef
		var frontierEnd float64
		frontierEndSet := false

		for _, p := range items {
			intervalStart, intervalEnd := paragraphInterval(p)
			if len(current) > 0 && frontierEndSet && intervalStart > frontierEnd+windowSeconds {
				temporalComponents = append(temporalComponents, current)
				current = nil
				frontierEndSet = false
			}
			current = append(current, p)
			if !frontierEndSet {
				frontierEnd = intervalEnd
				frontierEndSet = true
			} else if intervalEnd > frontierEnd {
				frontierEnd = intervalEnd
			}
		}
		if len(current) > 0 {
			temporalComponents = append(temporalComponents, current)
		}

		// 在每个时间连通分量内按预算切块
		for _, component := range temporalComponents {
			var batch []ParagraphRef
			batchChars := 0
			for _, p := range component {
				contentLen := len(p.Content)
				if len(batch) > 0 && (len(batch) >= cfg.MaxParagraphsPerCall || batchChars+contentLen > cfg.MaxCharsPerCall) {
					groups = append(groups, SegmentGroup{Source: source, Paragraphs: batch})
					batch = nil
					batchChars = 0
				}
				batch = append(batch, p)
				batchChars += contentLen
			}
			if len(batch) > 0 {
				groups = append(groups, SegmentGroup{Source: source, Paragraphs: batch})
			}
		}
	}

	// 按首段时间排序
	sort.Slice(groups, func(i, j int) bool {
		aAnchor := groupAnchor(groups[i])
		bAnchor := groupAnchor(groups[j])
		if aAnchor != bAnchor {
			return aAnchor < bAnchor
		}
		return groups[i].Source < groups[j].Source
	})

	return groups
}

// sortByTime 按段落时间排序。
func sortByTime(paragraphs []ParagraphRef) {
	sort.Slice(paragraphs, func(i, j int) bool {
		a := paragraphAnchor(paragraphs[i])
		b := paragraphAnchor(paragraphs[j])
		return a < b
	})
}

// paragraphAnchor 返回段落的锚点时间。
func paragraphAnchor(p ParagraphRef) float64 {
	if p.EventTimeStart != nil {
		return *p.EventTimeStart
	}
	if p.EventTime != nil {
		return *p.EventTime
	}
	if p.EventTimeEnd != nil {
		return *p.EventTimeEnd
	}
	return p.CreatedAt
}

// paragraphInterval 返回段落的时间区间 [start, end]。
func paragraphInterval(p ParagraphRef) (float64, float64) {
	start := paragraphAnchor(p)
	end := start
	if p.EventTimeEnd != nil {
		end = *p.EventTimeEnd
	} else if p.EventTime != nil {
		end = *p.EventTime
	}
	if end < start {
		start, end = end, start
	}
	return start, end
}

// groupAnchor 返回分组首段时间。
func groupAnchor(g SegmentGroup) float64 {
	if len(g.Paragraphs) == 0 {
		return 0
	}
	return paragraphAnchor(g.Paragraphs[0])
}

// EpisodeDraft 是一个切分出的情景草稿。
type EpisodeDraft struct {
	Title           string
	Summary         string
	ParagraphHashes []string
	Participants    []string
	Keywords        []string
	TimeStart       *float64
	TimeEnd         *float64
	LLMConfidence   float64
}

// SegmentConfig 是 LLM 切分服务的配置。
type SegmentConfig struct {
	MaxParagraphsPerCall int
	MaxCharsPerCall      int
}

// SegmentByTimeAndBudget 是纯规则切分（不依赖 LLM），
// 按时间间隔 + 字符预算生成分段。
//
// 当 LLM 不可用时作为 fallback，对应 Python 版 segmentation_model == "fallback_rule"。
func SegmentByTimeAndBudget(paragraphs []ParagraphRef, cfg SegmentationConfig) []EpisodeDraft {
	groups := GroupParagraphs(paragraphs, cfg)
	var episodes []EpisodeDraft
	for _, group := range groups {
		if len(group.Paragraphs) == 0 {
			continue
		}
		var hashes []string
		var participants []string
		seenParticipants := make(map[string]bool)
		for _, p := range group.Paragraphs {
			hashes = append(hashes, p.Hash)
			for _, name := range p.Participants {
				key := strings.ToLower(name)
				if !seenParticipants[key] {
					seenParticipants[key] = true
					participants = append(participants, name)
				}
			}
		}

		start, end := paragraphInterval(group.Paragraphs[0])
		for _, p := range group.Paragraphs[1:] {
			s, e := paragraphInterval(p)
			if s < start {
				start = s
			}
			if e > end {
				end = e
			}
		}

		keywords := deriveKeywords(group.Paragraphs, 12)

		// 构建摘要（取前 N 个字符拼接）
		summary := buildSummary(group.Paragraphs, 200)

		episodes = append(episodes, EpisodeDraft{
			Title:           deriveTitle(group.Paragraphs),
			Summary:         summary,
			ParagraphHashes: hashes,
			Participants:    participants[:min(len(participants), 16)],
			Keywords:        keywords,
			TimeStart:       &start,
			TimeEnd:         &end,
			LLMConfidence:   0.3, // 规则切分置信度低
		})
	}
	return episodes
}

// deriveKeywords 从段落内容提取关键词。
//
// 对应 Python 版 _derive_keywords。
func deriveKeywords(paragraphs []ParagraphRef, limit int) []string {
	tokenCount := make(map[string]int)
	tokenRe := regexp.MustCompile(`[A-Za-z0-9_\x{4e00}-\x{9fff}]{2,}`)
	stopWords := map[string]bool{
		"the": true, "and": true, "that": true, "this": true, "with": true,
		"from": true, "for": true, "have": true, "will": true,
		"我们": true, "你们": true, "他们": true, "以及": true,
		"一个": true, "这个": true, "那个": true, "然后": true,
		"因为": true, "所以": true,
	}

	for _, p := range paragraphs {
		text := strings.ToLower(p.Content)
		for _, token := range tokenRe.FindAllString(text, -1) {
			if stopWords[token] {
				continue
			}
			tokenCount[token]++
		}
	}

	type kwFreq struct {
		kw   string
		freq int
	}
	var kws []kwFreq
	for kw, freq := range tokenCount {
		kws = append(kws, kwFreq{kw, freq})
	}
	sort.Slice(kws, func(i, j int) bool {
		if kws[i].freq == kws[j].freq {
			return kws[i].kw < kws[j].kw
		}
		return kws[i].freq > kws[j].freq
	})

	if len(kws) > limit {
		kws = kws[:limit]
	}
	result := make([]string, len(kws))
	for i, k := range kws {
		result[i] = k.kw
	}
	return result
}

// deriveTitle 从段落内容生成标题。
func deriveTitle(paragraphs []ParagraphRef) string {
	if len(paragraphs) == 0 {
		return "未命名情景"
	}
	first := paragraphs[0].Content
	if len(first) > 30 {
		return first[:30] + "..."
	}
	return first
}

// buildSummary 构建情景摘要。
func buildSummary(paragraphs []ParagraphRef, maxLen int) string {
	var sb strings.Builder
	for _, p := range paragraphs {
		sb.WriteString(p.Content)
		sb.WriteString(" ")
		if sb.Len() >= maxLen {
			break
		}
	}
	summary := sb.String()
	if len(summary) > maxLen {
		summary = summary[:maxLen] + "..."
	}
	return summary
}

// ProfileSection 是人物画像的一个段落。
type ProfileSection struct {
	Title string
	Items []string
}

// BuildProfileText 构建结构化人物画像文本。
//
// 对应 Python 版 profile_text.build_structured_profile_text。
func BuildProfileText(personID, primaryName string, aliases []string, sections []ProfileSection) string {
	var lines []string
	lines = append(lines, "# 人物画像")
	lines = append(lines, fmt.Sprintf("人物ID: %s", personID))
	lines = append(lines, fmt.Sprintf("主称呼: %s", primaryName))
	aliasText := strings.Join(aliases, "、")
	lines = append(lines, fmt.Sprintf("别名: %s", aliasText))

	for _, section := range sections {
		lines = append(lines, "", fmt.Sprintf("## %s", section.Title))
		if len(section.Items) == 0 {
			lines = append(lines, "- 暂无")
		} else {
			lines = append(lines, section.Items...)
		}
	}

	return strings.Join(lines, "\n")
}

// ProfileEvidence 是一条画像证据。
type ProfileEvidence struct {
	Source       string
	Content      string
	Score        float64
	EvidenceType string
}

// AggregateProfile 从证据列表聚合人物画像段落。
//
// 对应 Python 版 PersonProfileService 的证据聚合逻辑：
// 按来源类型分组，去重并裁剪。
func AggregateProfile(evidence []ProfileEvidence) []ProfileSection {
	identitySettings := dedupeStrings(filterByType(evidence, "identity"), 4)
	relationshipSettings := dedupeStrings(filterByType(evidence, "relationship"), 4)
	stableFacts := dedupeStrings(filterByType(evidence, "fact"), 6)
	interactionPrefs := dedupeStrings(filterByType(evidence, "preference"), 5)
	recentInteractions := dedupeStrings(filterByType(evidence, "recent"), 3)
	uncertainNotes := dedupeStrings(filterByType(evidence, "uncertain"), 3)

	return []ProfileSection{
		{Title: "身份设定", Items: identitySettings},
		{Title: "关系设定", Items: relationshipSettings},
		{Title: "稳定了解", Items: stableFacts},
		{Title: "相处偏好", Items: interactionPrefs},
		{Title: "近期互动", Items: recentInteractions},
		{Title: "不确定信息", Items: uncertainNotes},
		{Title: "维护备注", Items: []string{"- 自动画像仅供内部参考；若与当前对话冲突，以当前对话为准。"}},
	}
}

// filterByType 按证据类型过滤并返回内容列表。
func filterByType(evidence []ProfileEvidence, evidenceType string) []string {
	var result []string
	for _, e := range evidence {
		if e.EvidenceType == evidenceType {
			result = append(result, e.Content)
		}
	}
	return result
}

// dedupeStrings 去重并裁剪字符串列表。
//
// 对应 Python 版 dedupe_profile_bullets。
func dedupeStrings(values []string, limit int) []string {
	seen := make(map[string]bool)
	var result []string
	for _, v := range values {
		cleaned := strings.TrimSpace(v)
		if cleaned == "" {
			continue
		}
		for strings.HasPrefix(cleaned, "-") {
			cleaned = strings.TrimSpace(cleaned[1:])
		}
		if cleaned == "" {
			continue
		}
		item := "- " + cleaned
		key := strings.ToLower(item)
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, item)
		if len(result) >= limit {
			break
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// min 返回两个整数中的较小值。
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// FormatTime 格式化时间戳为可读字符串。
func FormatTime(ts float64) string {
	if ts <= 0 {
		return ""
	}
	t := time.Unix(int64(ts), 0)
	return t.Format("2006-01-02 15:04:05")
}
