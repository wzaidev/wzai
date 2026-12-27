package chatutils

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// NoSplitMarker 是 LLM 判断「无需拆分」时返回的标记。
const NoSplitMarker = "no_split"

// SplitterPrompt 对应 Python llm_sentence_splitter._SPLITTER_PROMPT。
const SplitterPrompt = `
请不要思考，快速地把下面的回复进行断句，按自然语义拆成若干条适合逐条发送的消息。
要求：
1. 只能返回 JSON 字符串数组，例如 ["第一句。", "第二句？"]，不要 Markdown、解释或代码块。
2. 只能在原文已有字符之间选择切分位置，不能改写文本、增删或调整顺序。
3. 不要把括号、引号、颜文字或代码从中间拆开。如果是单独的句子，不要在在结尾留逗号。
4. 如果是完整代码，公式，或者整理阅读更合适的文段，不需要拆分，返回"no_split"。
5. 如果是本身比较短，或者表意清晰的句子，不需要拆分，返回"no_split"。

原文：
`

// TextCompletionFunc 是断句所需的模型调用抽象。
//
// Python 版使用 LLMServiceClient(task_name="fast_model", request_type="response.splitter")；
// Go 版由调用方适配 internal/llm.Manager，避免本包直接依赖任务负载均衡细节。
type TextCompletionFunc func(ctx context.Context, taskName, prompt string) (string, error)

// NormalizeJSONPayload 去除模型偶尔添加的 Markdown JSON 代码块包装。
//
// 对应 Python：_normalize_json_payload。
func NormalizeJSONPayload(payload string) string {
	normalized := strings.TrimSpace(payload)
	if strings.HasPrefix(normalized, "```json") && strings.HasSuffix(normalized, "```") {
		return strings.TrimSpace(normalized[7 : len(normalized)-3])
	}
	if strings.HasPrefix(normalized, "```") && strings.HasSuffix(normalized, "```") {
		return strings.TrimSpace(normalized[3 : len(normalized)-3])
	}
	return normalized
}

// IsNoSplitMarker 判断模型返回的是否为「不拆分」标记，兼容 JSON 字符串写法。
//
// 对应 Python：_is_no_split_marker。
func IsNoSplitMarker(payload string) bool {
	return strings.TrimSpace(strings.Trim(strings.TrimSpace(payload), `"`)) == NoSplitMarker
}

// normalizePunctuationRune 把全角/中文标点按一一对应归一，用于宽松比较。
//
// 对应 Python：_PUNCTUATION_TABLE。
func normalizePunctuationRune(r rune) rune {
	switch r {
	case 0x3000:
		return ' '
	case 0x3002:
		return '.'
	case 0x3001:
		return ','
	case 0x2018, 0x2019:
		return '\''
	case 0x201C, 0x201D:
		return '"'
	case 0x3010:
		return '['
	case 0x3011:
		return ']'
	case 0x300A:
		return '<'
	case 0x300B:
		return '>'
	}
	// 全角 ASCII（含 ，。！？～等）：U+FF01..U+FF5E 映射到 U+0021..U+007E。
	if r >= 0xFF01 && r <= 0xFF5E {
		return r - 0xFEE0
	}
	return r
}

// stripWhitespace 去除全部空白字符并归一标点，用于宽松比较。
//
// 对应 Python：_strip_whitespace。
func stripWhitespace(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		b.WriteRune(normalizePunctuationRune(r))
	}
	return b.String()
}

// mapSentencesToOriginal 按各句的非空白字符数把切分位置映射回原文。
//
// 对应 Python：_map_sentences_to_original。
func mapSentencesToOriginal(text string, sentences []string) []string {
	counts := make([]int, 0, len(sentences))
	for _, sentence := range sentences {
		count := len([]rune(stripWhitespace(sentence)))
		if count > 0 {
			counts = append(counts, count)
		}
	}
	if len(counts) == 0 {
		return nil
	}

	runes := []rune(text)
	result := make([]string, 0, len(counts))
	start := 0
	consumed := 0
	target := 0
	for index, count := range counts {
		target += count
		if index == len(counts)-1 {
			result = append(result, string(runes[start:]))
			break
		}
		end := start
		for consumed < target && end < len(runes) {
			if !unicode.IsSpace(runes[end]) {
				consumed++
			}
			end++
		}
		sentenceEnd := end
		for end < len(runes) && unicode.IsSpace(runes[end]) {
			end++
		}
		// 段尾逗号后的空白要保留，供分隔符还原；其他句间空白直接丢弃。
		if sentenceEnd > start && (runes[sentenceEnd-1] == '，' || runes[sentenceEnd-1] == ',') {
			result = append(result, string(runes[start:end]))
		} else {
			result = append(result, string(runes[start:sentenceEnd]))
		}
		start = end
	}
	return result
}

// ExtractTrailingComma 将段尾逗号移入分隔符。
//
// 对应 Python：_extract_trailing_comma。
func ExtractTrailingComma(sentence string) (string, string) {
	content := strings.TrimRight(sentence, "，, \t\r\n")
	separator := sentence[len(content):]
	if strings.TrimSpace(content) != "" && (strings.Contains(separator, "，") || strings.Contains(separator, ",")) {
		return content, separator
	}
	return sentence, ""
}

// SplitTextWithLLM 调用 LLM 断句，并返回兼容规则断句器的句子元组。
//
// 对应 Python：llm_sentence_splitter.split_text_with_llm。
func SplitTextWithLLM(ctx context.Context, complete TextCompletionFunc, text string) ([]SentenceSegment, error) {
	if text == "" {
		return nil, nil
	}
	raw, err := complete(ctx, "fast_model", SplitterPrompt+text)
	if err != nil {
		return nil, fmt.Errorf("LLM 断句调用失败: %w", err)
	}
	payload := NormalizeJSONPayload(raw)

	if IsNoSplitMarker(payload) {
		content, separator := ExtractTrailingComma(text)
		return []SentenceSegment{{Content: content, Separator: separator}}, nil
	}

	var sentences []string
	if err := json.Unmarshal([]byte(payload), &sentences); err != nil {
		return nil, fmt.Errorf("LLM 断句结果不是合法 JSON 数组: %w", err)
	}
	if len(sentences) == 0 {
		return nil, fmt.Errorf("LLM 断句结果必须是非空字符串数组")
	}
	if len(sentences) == 1 && sentences[0] == NoSplitMarker {
		content, separator := ExtractTrailingComma(text)
		return []SentenceSegment{{Content: content, Separator: separator}}, nil
	}

	// 模型常自行增删空格，校验时忽略全部空白，仅要求其余字符完整保留。
	comparisonText := stripWhitespace(text)
	reconstructed := stripWhitespace(strings.Join(sentences, ""))
	if reconstructed != comparisonText {
		originalRunes := []rune(comparisonText)
		returnedRunes := []rune(reconstructed)
		mismatch := len(originalRunes)
		if len(returnedRunes) < mismatch {
			mismatch = len(returnedRunes)
		}
		for i := 0; i < len(originalRunes) && i < len(returnedRunes); i++ {
			if originalRunes[i] != returnedRunes[i] {
				mismatch = i
				break
			}
		}
		contextStart := mismatch - 20
		if contextStart < 0 {
			contextStart = 0
		}
		contextEnd := mismatch + 21
		if contextEnd > len(originalRunes) {
			contextEnd = len(originalRunes)
		}
		originalFragment := string(originalRunes[contextStart:contextEnd])
		returnedFragment := ""
		if contextStart < len(returnedRunes) {
			end := contextEnd
			if end > len(returnedRunes) {
				end = len(returnedRunes)
			}
			returnedFragment = string(returnedRunes[contextStart:end])
		}
		return nil, fmt.Errorf(
			"LLM 断句结果未完整保留原文（忽略空白后）：首个差异位置=%d，原文长度=%d，结果长度=%d，原文片段=%q，结果片段=%q",
			mismatch, len(originalRunes), len(returnedRunes), originalFragment, returnedFragment,
		)
	}

	originalSentences := mapSentencesToOriginal(text, sentences)
	result := make([]SentenceSegment, 0, len(originalSentences))
	for _, sentence := range originalSentences {
		content, separator := ExtractTrailingComma(sentence)
		result = append(result, SentenceSegment{Content: content, Separator: separator})
	}
	return result, nil
}
