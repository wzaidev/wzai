package maisaka

// 本文件移植 src/maisaka/jargon_context_matcher.py 的纯逻辑部分。
//
// 基于当前上下文的黑话机械匹配：从用户消息文本中找到黑话库里的词，
// 按出现顺序、词频、高频词加权打分，取前若干条构造参考消息。

import (
	"regexp"
	"strings"
)

// MaxJargonReferenceMatches 构造参考消息时最多取多少条黑话。
const MaxJargonReferenceMatches = 10

// JargonReferenceHeader 是参考消息的固定头部。
const JargonReferenceHeader = "以下释义来自当前上下文中部分词汇的猜测含义，仅作理解聊天语境的参考，不一定为真，需要根据情景理解："

// JargonReferenceDisplayPrefix 是参考消息的展示前缀。
const JargonReferenceDisplayPrefix = "<jargon>"

var plannerMessagePrefixRE = regexp.MustCompile(`(?im)^<message\b[^>]*>\s*`)
var jargonReferenceItemRE = regexp.MustCompile(`^\s*(?:\d+\.\s*)?(?P<content>.+?)：`)

// JargonCandidate 是一个黑话候选词。
type JargonCandidate struct {
	Content       string
	Meaning       string
	Count         int
	IsGlobal      bool
	SessionIDDict string
}

// HighFrequencyTermSummary 是高频词参与打分时实际用到的字段。
type HighFrequencyTermSummary struct {
	Term            string
	Rank            int
	OccurrenceCount int
}

// JargonMatch 是一次黑话命中的打分结果，对应 _JargonMatch。
type JargonMatch struct {
	Content            string
	Meaning            string
	Score              float64
	FirstMessageIndex  int
	JargonCount        int
	HighFrequencyTerm  string
	HighFrequencyRank  int
	HighFrequencyCount int
}

// NormalizeMatchText 把文本规范化为匹配键（小写、压缩空白）。
func NormalizeMatchText(text string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(text))), " ")
}

// ContainsMechanicalMatch 判断规范化后的文本是否包含规范化后的词条。
func ContainsMechanicalMatch(normalizedText, normalizedTerm string) bool {
	return strings.Contains(normalizedText, normalizedTerm)
}

// CalculateMatchScore 计算一次命中的得分。
//
// 对应 Python 的 _calculate_match_score。
func CalculateMatchScore(candidateCount, firstMessageIndex, highFrequencyRank, highFrequencyCount int, hitHighFrequency bool) float64 {
	highFrequencyScore := 0.0
	if hitHighFrequency {
		highFrequencyScore = 1000.0 + float64(highFrequencyCount)*2.0
		if highFrequencyRank > 0 {
			highFrequencyScore += maxFloat64(0.0, 100.0-float64(highFrequencyRank))
		}
	}
	return float64(candidateCount) + highFrequencyScore - float64(firstMessageIndex)*0.01
}

// MatchJargonsForContext 返回当前上下文机械命中的黑话，按权重取前若干条。
//
// 对应 Python 的 match_jargons_for_context。
// userTexts 是已提取的其他用户消息文本（按时间顺序）。
func MatchJargonsForContext(userTexts []string, candidates []JargonCandidate, highFreq map[string]HighFrequencyTermSummary, limit int) []JargonMatch {
	if limit < 1 {
		limit = 1
	}
	matchesByContent := make(map[string]JargonMatch)

	for messageIndex, text := range userTexts {
		normalizedText := NormalizeMatchText(text)
		if normalizedText == "" {
			continue
		}
		for _, candidate := range candidates {
			contentKey := NormalizeMatchText(candidate.Content)
			if contentKey == "" {
				continue
			}
			if _, exists := matchesByContent[contentKey]; exists {
				continue
			}
			if !ContainsMechanicalMatch(normalizedText, contentKey) {
				continue
			}
			term, hit := highFreq[contentKey]
			highFrequencyRank := 0
			highFrequencyCount := 0
			if hit {
				highFrequencyRank = term.Rank
				highFrequencyCount = term.OccurrenceCount
			}
			matchesByContent[contentKey] = JargonMatch{
				Content:            candidate.Content,
				Meaning:            candidate.Meaning,
				Score:              CalculateMatchScore(candidate.Count, messageIndex, highFrequencyRank, highFrequencyCount, hit),
				FirstMessageIndex:  messageIndex,
				JargonCount:        candidate.Count,
				HighFrequencyTerm:  term.Term,
				HighFrequencyRank:  highFrequencyRank,
				HighFrequencyCount: highFrequencyCount,
			}
		}
	}

	out := make([]JargonMatch, 0, len(matchesByContent))
	for _, m := range matchesByContent {
		out = append(out, m)
	}
	sortJargonMatches(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// sortJargonMatches 按 (score 降序, firstMessageIndex 升序, content 长度降序, content 升序) 排序。
func sortJargonMatches(matches []JargonMatch) {
	for i := 1; i < len(matches); i++ {
		for j := i; j > 0 && jargonLess(matches[j], matches[j-1]); j-- {
			matches[j], matches[j-1] = matches[j-1], matches[j]
		}
	}
}

func jargonLess(a, b JargonMatch) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	if a.FirstMessageIndex != b.FirstMessageIndex {
		return a.FirstMessageIndex < b.FirstMessageIndex
	}
	if len(a.Content) != len(b.Content) {
		return len(a.Content) > len(b.Content)
	}
	return a.Content < b.Content
}

// ExtractJargonReferenceContents 从已有黑话参考消息文本中提取已注入过的词条内容。
//
// 对应 Python 的 extract_jargon_reference_contents_from_text。
func ExtractJargonReferenceContents(content string) map[string]struct{} {
	contents := make(map[string]struct{})
	for _, line := range strings.Split(content, "\n") {
		if strings.TrimSpace(line) == JargonReferenceHeader {
			continue
		}
		if matched := extractJargonContentFromLine(line); matched != "" {
			contents[matched] = struct{}{}
		}
	}
	return contents
}

func extractJargonContentFromLine(line string) string {
	normalized := strings.TrimSpace(line)
	// 去掉行首 "数字. "
	normalized = regexp.MustCompile(`^\s*\d+\.\s*`).ReplaceAllString(normalized, "")
	match := jargonReferenceItemRE.FindStringSubmatch(normalized)
	if len(match) < 2 {
		return ""
	}
	return strings.TrimSpace(match[1])
}

// IsJargonReferenceText 判断一段文本是否是黑话参考消息。
func IsJargonReferenceText(content string) bool {
	text := plannerMessagePrefixRE.ReplaceAllString(strings.TrimSpace(content), "")
	text = strings.TrimLeft(text, " ")
	return strings.HasPrefix(text, JargonReferenceDisplayPrefix) || strings.HasPrefix(text, JargonReferenceHeader)
}

// StripPlannerMessagePrefix 去掉消息文本开头的 <message ...> 前缀。
func StripPlannerMessagePrefix(text string) string {
	return plannerMessagePrefixRE.ReplaceAllString(text, "")
}

func maxFloat64(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
