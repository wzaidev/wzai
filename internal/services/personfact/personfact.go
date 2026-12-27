// Package personfact 通过 LLM JSON 输出核验人物事实。
//
// 对应 Python 版 src/services/person_fact_verifier.py：
//   - 核验自动提取的人物事实是否能由目标用户原始发言直接支持
package personfact

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/llm"
)

// 日志器。
var log = logger.Get("person_fact_verifier")

// temporaryMarkers 是临时性标记词，对应 Python 版 _TEMPORARY_MARKERS。
var temporaryMarkers = []string{"今天", "昨天", "明天", "刚才", "暂时", "可能", "似乎", "也许", "打算", "计划"}

// otherSubjectPrefixes 是其他主语前缀。
var otherSubjectPrefixes = []string{"我们", "我朋友", "我的朋友", "我同事", "我的同事", "我妈", "我爸", "我家人"}

// selfPrefixes 是第一人称前缀。
var selfPrefixes = []string{"我", "本人", "自己"}

// thirdPersonPrefixes 是第三人称前缀。
var thirdPersonPrefixes = []string{"他", "她", "用户", "该用户"}

// normalizedText 对文本做 NFKC 规范化并移除非单词字符，对应 Python 版 _normalized_text。
func normalizedText(value string) string {
	// Go 没有 unicodedata.normalize NFKC，用简单的大小写折叠与符号移除近似。
	var b strings.Builder
	for _, r := range value {
		r = unicode.ToLower(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// predicate 提取谓语部分，对应 Python 版 _predicate。
func predicate(value string, personName string, firstPerson bool) string {
	normalized := normalizedText(value)
	if firstPerson {
		for _, prefix := range otherSubjectPrefixes {
			if strings.HasPrefix(normalized, normalizedText(prefix)) {
				return ""
			}
		}
	}
	var prefixes []string
	if firstPerson {
		prefixes = selfPrefixes
	} else {
		prefixes = append([]string{personName}, thirdPersonPrefixes...)
	}
	// 按长度降序排序。
	sortedPrefixes := make([]string, len(prefixes))
	copy(sortedPrefixes, prefixes)
	for i := 0; i < len(sortedPrefixes); i++ {
		for j := i + 1; j < len(sortedPrefixes); j++ {
			if len(normalizedText(sortedPrefixes[j])) > len(normalizedText(sortedPrefixes[i])) {
				sortedPrefixes[i], sortedPrefixes[j] = sortedPrefixes[j], sortedPrefixes[i]
			}
		}
	}
	for _, prefix := range sortedPrefixes {
		np := normalizedText(prefix)
		if np == "" {
			continue
		}
		if strings.HasPrefix(normalized, np) {
			pred := normalized[len(np):]
			if len(pred) >= 2 {
				return pred
			}
		}
	}
	return ""
}

// VerifyDirectPersonFact 核验人物事实，对应 Python 版 verify_direct_person_fact。
// 这是一个纯逻辑函数，不需要 LLM。
func VerifyDirectPersonFact(fact, evidenceMessageID, evidenceQuote, personID, personName, sessionID string) bool {
	if fact == "" || evidenceMessageID == "" || evidenceQuote == "" || personID == "" || sessionID == "" {
		return false
	}
	quote := normalizedText(evidenceQuote)
	if quote == "" {
		return false
	}
	for _, marker := range temporaryMarkers {
		if strings.Contains(quote, marker) {
			return false
		}
	}
	sourcePred := predicate(evidenceQuote, personName, true)
	factPred := predicate(fact, personName, false)
	if sourcePred == "" || sourcePred != factPred {
		return false
	}
	return true
}

// FactItem 是 LLM 提取的事实项。
type FactItem struct {
	Fact              string `json:"fact"`
	EvidenceMessageID string `json:"evidence_message_id"`
	EvidenceQuote     string `json:"evidence_quote"`
}

// ExtractFacts 通过 LLM 从用户发言中提取人物事实，对应 Python 版 _extract_facts。
func ExtractFacts(ctx context.Context, manager *llm.Manager, personName, replyText, userEvidenceText string) ([]FactItem, error) {
	if manager == nil {
		return nil, fmt.Errorf("LLM 管理器未初始化")
	}
	prompt := fmt.Sprintf(`你要从用户原始发言中提取"关于%s的稳定事实"。

目标人物：%s
用户原始发言证据：
%s

机器人回复：
%s

请只提取满足以下条件的事实：
1. 事实值必须能被"目标用户原始发言"直接支持。
2. 明确是关于目标人物本人的信息。
3. 具有相对稳定性，可以作为长期记忆保存。
4. 用简洁中文陈述句表达。

严格输出 JSON 数组，每项包含 fact、evidence_message_id、evidence_quote。
如果没有可写入的事实，输出 []`, personName, personName, userEvidenceText, replyText)

	req := &llm.ChatRequest{
		Messages:       []llm.ContentMessage{llm.UserText(prompt)},
		ResponseFormat: &llm.ResponseFormat{Type: "json_object"},
	}
	resp, _, err := manager.Complete("utils", req)
	if err != nil {
		return nil, fmt.Errorf("事实提取模型调用失败: %w", err)
	}
	return ParseFactItems(resp.Content), nil
}

// ParseFactItems 解析提取结果，对应 Python 版 _parse_fact_items。
func ParseFactItems(raw string) []FactItem {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	// 尝试 JSON 解析（Go 的 encoding/json 会拒绝尾随逗号等）。
	items := parseJSONArray(raw)
	if items == nil {
		return nil
	}
	var result []FactItem
	seen := map[string]struct{}{}
	for _, item := range items {
		fact := strings.TrimSpace(item.Fact)
		if len(fact) < 4 {
			continue
		}
		if _, ok := seen[fact]; ok {
			continue
		}
		seen[fact] = struct{}{}
		result = append(result, item)
	}
	if len(result) > 5 {
		result = result[:5]
	}
	return result
}

// codeFencePattern 匹配 markdown 代码围栏。
var codeFencePattern = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)\\s*```")

// parseJSONArray 尝试从文本中解析 JSON 数组。
func parseJSONArray(text string) []FactItem {
	text = strings.TrimSpace(text)
	// 剥离代码围栏。
	if m := codeFencePattern.FindStringSubmatch(text); len(m) >= 2 {
		text = strings.TrimSpace(m[1])
	}
	// 尝试直接解析。
	if items, ok := tryParseItems(text); ok {
		return items
	}
	// 尝试提取数组片段。
	start := strings.Index(text, "[")
	end := strings.LastIndex(text, "]")
	if start >= 0 && end > start {
		if items, ok := tryParseItems(text[start : end+1]); ok {
			return items
		}
	}
	return nil
}

// tryParseItems 尝试解析 JSON 数组为 FactItem 列表。
func tryParseItems(text string) ([]FactItem, bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "[") {
		return nil, false
	}
	var items []FactItem
	if err := json.Unmarshal([]byte(text), &items); err != nil {
		return nil, false
	}
	return items, true
}

// LooksEphemeral 判断文本是否是临时性内容，对应 Python 版 _looks_ephemeral。
func LooksEphemeral(text string) bool {
	content := strings.TrimSpace(text)
	if content == "" {
		return true
	}
	ephemeralMarkers := []string{"哈哈", "好的", "收到", "嗯嗯", "晚安", "早安", "拜拜", "谢谢", "在吗", "？"}
	if len([]rune(content)) <= 8 {
		for _, marker := range ephemeralMarkers {
			if strings.Contains(content, marker) {
				return true
			}
		}
	}
	return false
}
