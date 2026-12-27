package chatutils

import (
	"math/rand"
	"regexp"
	"strings"
	"unicode"
)

// Float64Source 是 [0,1) 随机数来源；为 nil 时使用 math/rand 全局实例。
//
// Python 版直接使用 random.random()；Go 版把随机源显式化，便于测试确定性。
type Float64Source func() float64

func randomFloat(r Float64Source) float64 {
	if r != nil {
		return r()
	}
	return rand.Float64()
}

// SentenceSegment 是断句结果：内容与紧随其后的分隔符。
//
// 对应 Python：_split_into_sentence_segments 返回的 (sentence, separator) 元组。
type SentenceSegment struct {
	Content   string
	Separator string
}

// ProcessedResponseSegment 是回复后处理产生的单条消息及其发送提示。
//
// 对应 Python：utils.ProcessedResponseSegment。
type ProcessedResponseSegment struct {
	Text          string
	QuotePrevious bool
	// Separator 是原始文本中紧跟本段的分隔符；多段压缩合并时用于恢复停顿。
	Separator string
	// IsCorrection 表示该段是错别字纠正内容，始终独占一条消息。
	IsCorrection bool
}

var (
	multiNewlinePattern = regexp.MustCompile(`\n\s*\n+`)
	newlineBeforeSep    = regexp.MustCompile(`\n\s*([，,。;\s])`)
	sepBeforeNewline    = regexp.MustCompile(`([，,。;\s])\s*\n`)
	inlineNewline       = regexp.MustCompile(`[^\S\r\n]*[\r\n]+[^\S\r\n]*`)
)

// SplitIntoSentenceSegments 将文本分割成 (句子, 尾随分隔符) 元组，并按概率合并。
//
// 对应 Python：utils._split_into_sentence_segments。
// 分割点：， , 。 ; 空格 换行；引号内部不分割；空格左右都是字母数字时不分割；
// 分隔符紧邻冒号时不分割；换行强制分割。
func SplitIntoSentenceSegments(text string, randFloat Float64Source) []SentenceSegment {
	// 预处理：处理多余的换行符及其与其它分隔符的组合。
	text = multiNewlinePattern.ReplaceAllString(text, "\n")
	text = newlineBeforeSep.ReplaceAllString(text, "\n$1")
	text = sepBeforeNewline.ReplaceAllString(text, "$1\n")

	runes := []rune(text)
	lenText := len(runes)
	if lenText < 3 {
		if randomFloat(randFloat) < 0.01 {
			segments := make([]SentenceSegment, 0, lenText)
			for _, r := range runes {
				segments = append(segments, SentenceSegment{Content: string(r)})
			}
			return segments
		}
		return []SentenceSegment{{Content: text}}
	}

	quoteChars := map[rune]bool{
		'"': true, '\'': true, '“': true, '”': true,
		'‘': true, '’': true, '「': true, '」': true,
		'『': true, '』': true,
	}
	insideQuote := make([]bool, lenText)
	inQuote := false
	var currentQuote rune
	for idx, ch := range runes {
		if quoteChars[ch] {
			if !inQuote {
				inQuote = true
				currentQuote = ch
			} else if ch == currentQuote ||
				((ch == '"' || ch == '\'') && (currentQuote == '"' || currentQuote == '\'')) {
				inQuote = false
				currentQuote = 0
			}
			insideQuote[idx] = false
			continue
		}
		insideQuote[idx] = inQuote
	}

	separators := map[rune]bool{'，': true, ',': true, ' ': true, '。': true, ';': true, '\n': true}
	segments := make([]SentenceSegment, 0, lenText/4+1)
	var current strings.Builder

	for i := 0; i < lenText; i++ {
		ch := runes[i]
		if !separators[ch] {
			current.WriteRune(ch)
			continue
		}

		canSplit := true
		if insideQuote[i] {
			// 引号内部一律不作为分割点（包括换行）。
			canSplit = false
		} else if ch != '\n' {
			// 检查分隔符左右是否有冒号（中英文）。
			if i > 0 && (runes[i-1] == ':' || runes[i-1] == '：') {
				canSplit = false
			}
			if i < lenText-1 && (runes[i+1] == ':' || runes[i+1] == '：') {
				canSplit = false
			}
			// 空格的特殊情况：破折号旁不分割；字母数字之间不分割。
			if canSplit && ch == ' ' && i > 0 && i < lenText-1 {
				prev, next := runes[i-1], runes[i+1]
				if prev == '-' || prev == '—' || next == '-' || next == '—' {
					canSplit = false
				} else {
					prevAlnum := unicode.IsDigit(prev) || IsEnglishLetter(prev)
					nextAlnum := unicode.IsDigit(next) || IsEnglishLetter(next)
					if prevAlnum && nextAlnum {
						canSplit = false
					}
				}
			}
		}

		if canSplit {
			// 只有当前段不为空时才添加；空段仅保留空格/换行分隔符。
			if current.Len() > 0 {
				segments = append(segments, SentenceSegment{Content: current.String(), Separator: string(ch)})
			} else if ch == ' ' || ch == '\n' {
				segments = append(segments, SentenceSegment{Content: "", Separator: string(ch)})
			}
			current.Reset()
		} else {
			current.WriteRune(ch)
		}
	}
	if current.Len() > 0 {
		segments = append(segments, SentenceSegment{Content: current.String()})
	}

	// 过滤掉内容与分隔符都为空的分段。
	filtered := segments[:0]
	for _, seg := range segments {
		if seg.Content != "" || seg.Separator != "" {
			filtered = append(filtered, seg)
		}
	}
	segments = filtered

	if len(segments) == 0 {
		if text != "" {
			return []SentenceSegment{{Content: text}}
		}
		return nil
	}

	// 根据原始文本长度决定分割强度；合并概率与分割强度相反。
	splitStrength := 0.7
	switch {
	case lenText < 12:
		splitStrength = 0.2
	case lenText < 32:
		splitStrength = 0.6
	}
	mergeProbability := 1.0 - splitStrength

	merged := make([]SentenceSegment, 0, len(segments))
	idx := 0
	for idx < len(segments) {
		cur := segments[idx]
		if idx+1 < len(segments) && cur.Content != "" && cur.Separator != "\n" &&
			randomFloat(randFloat) < mergeProbability {
			next := segments[idx+1]
			if next.Content != "" {
				merged = append(merged, SentenceSegment{
					Content:   cur.Content + cur.Separator + next.Content,
					Separator: next.Separator,
				})
			} else {
				merged = append(merged, SentenceSegment{Content: cur.Content, Separator: next.Separator})
			}
			idx += 2
			continue
		}
		merged = append(merged, cur)
		idx++
	}

	result := make([]SentenceSegment, 0, len(merged))
	for _, seg := range merged {
		if strings.TrimSpace(seg.Content) == "" {
			continue
		}
		normalized := inlineNewline.ReplaceAllString(seg.Content, " ")
		normalized = strings.TrimSpace(normalized)
		if normalized == "" {
			continue
		}
		result = append(result, SentenceSegment{Content: normalized, Separator: seg.Separator})
	}
	return result
}

// SplitIntoSentencesWRemovePunctuation 只返回句子内容（不保留分隔符）。
//
// 对应 Python：utils.split_into_sentences_w_remove_punctuation。
func SplitIntoSentencesWRemovePunctuation(text string, randFloat Float64Source) []string {
	segments := SplitIntoSentenceSegments(text, randFloat)
	out := make([]string, 0, len(segments))
	for _, seg := range segments {
		out = append(out, seg.Content)
	}
	return out
}

// MergeProcessedSegmentsToMaxCount 压缩回复段数量；纠正内容独占消息的边界优先于条数上限。
//
// 对应 Python：utils._merge_processed_segments_to_max_count。
func MergeProcessedSegmentsToMaxCount(segments []ProcessedResponseSegment, maxCount int) []ProcessedResponseSegment {
	if len(segments) <= maxCount {
		return segments
	}
	if maxCount <= 0 {
		return nil
	}

	segmentCount := len(segments)
	groupStarts := map[int]struct{}{0: {}}
	for index, segment := range segments {
		if segment.IsCorrection || segment.QuotePrevious {
			groupStarts[index] = struct{}{}
			if index+1 < segmentCount {
				groupStarts[index+1] = struct{}{}
			}
		}
	}

	// 在保留纠正消息边界后，用均匀分组策略填充其余可用分组。
	evenlySpaced := make([]int, 0, maxCount)
	startIndex := 0
	for groupIndex := 0; groupIndex < maxCount; groupIndex++ {
		remainingSegments := segmentCount - startIndex
		remainingGroups := maxCount - groupIndex
		groupSize := (remainingSegments + remainingGroups - 1) / remainingGroups
		evenlySpaced = append(evenlySpaced, startIndex)
		startIndex += groupSize
	}
	for _, candidate := range evenlySpaced {
		if len(groupStarts) >= maxCount {
			break
		}
		groupStarts[candidate] = struct{}{}
	}

	sortedStarts := make([]int, 0, len(groupStarts))
	for start := range groupStarts {
		sortedStarts = append(sortedStarts, start)
	}
	// 手动排序，避免引入 sort 仅用于此处；分组数量很小。
	for i := 1; i < len(sortedStarts); i++ {
		for j := i; j > 0 && sortedStarts[j] < sortedStarts[j-1]; j-- {
			sortedStarts[j], sortedStarts[j-1] = sortedStarts[j-1], sortedStarts[j]
		}
	}

	merged := make([]ProcessedResponseSegment, 0, len(sortedStarts))
	for groupIndex, groupStart := range sortedStarts {
		groupEnd := segmentCount
		if groupIndex+1 < len(sortedStarts) {
			groupEnd = sortedStarts[groupIndex+1]
		}
		group := segments[groupStart:groupEnd]
		var b strings.Builder
		for position, segment := range group {
			b.WriteString(segment.Text)
			if position < len(group)-1 {
				b.WriteString(segment.Separator)
			}
		}
		merged = append(merged, ProcessedResponseSegment{
			Text:          b.String(),
			QuotePrevious: group[0].QuotePrevious,
			Separator:     group[len(group)-1].Separator,
			IsCorrection:  group[0].IsCorrection,
		})
	}
	return merged
}
