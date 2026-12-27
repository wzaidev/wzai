// Package wordfreq 提供中文/英文词频统计的纯 Go 实现。
//
// 对应 Python 版 src/services/message_word_frequency_service.py：
// Python 版使用 jieba 分词；Go 版不引入 CGO 或外部词典依赖，
// 改用简单的 CJK bigram + 拉丁单词 tokenizer：
//   - 连续汉字按相邻二字组（bigram）切分
//   - 连续字母/数字/符号按词边界切分
//   - 停用词过滤、最小长度过滤、短语拼接逻辑保留
//
// 这套 tokenizer 足以支撑高频词统计与黑话挖掘的召回需求。
package wordfreq

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// WordFrequencyItem 是一条词频统计项，对应 Python 版 WordFrequencyItem。
type WordFrequencyItem struct {
	Term             string
	Count            int
	MessageCount     int
	Frequency        float64
	MessageFrequency float64
}

// 中文停用词集合，对应 Python 版 _CN_STOP_WORDS。
var cnStopWords = map[string]struct{}{
	"一些": {}, "一样": {}, "一定": {}, "一直": {}, "一条": {}, "一种": {},
	"一起": {}, "一下": {}, "一个": {}, "一会": {}, "一是": {}, "不是": {},
	"不过": {}, "不如": {}, "不能": {}, "不要": {}, "不用": {}, "不会": {},
	"为了": {}, "为什么": {}, "也是": {}, "也许": {}, "于是": {}, "什么": {},
	"他们": {}, "以后": {}, "以前": {}, "以及": {}, "按照": {}, "但是": {},
	"你们": {}, "你的": {}, "其实": {}, "其它": {}, "其他": {}, "只是": {},
	"只要": {}, "可以": {}, "可是": {}, "没有": {}, "各位": {}, "回复": {},
	"因为": {}, "因此": {}, "如果": {}, "它们": {}, "对于": {}, "对方": {},
	"就是": {}, "已经": {}, "并且": {}, "怎么": {}, "怎样": {}, "总之": {},
	"我们": {}, "我的": {}, "所以": {}, "所有": {}, "是否": {}, "是不是": {},
	"未知": {}, "未知用户": {}, "有人": {}, "有点": {}, "有没有": {},
	"无法访问": {}, "然后": {}, "现在": {}, "关于": {}, "根据": {}, "由于": {},
	"的话": {}, "直接": {}, "真的": {}, "真是": {}, "自己": {}, "虽然": {},
	"这是": {}, "通过": {}, "这个": {}, "这些": {}, "这么": {}, "这里": {},
	"这样": {}, "那个": {}, "那些": {}, "那么": {}, "那里": {}, "那样": {},
	"还是": {}, "还有": {}, "或者": {}, "而且": {}, "来说": {}, "知道": {},
	"一下子": {}, "一大": {}, "不了": {}, "之前": {}, "出来": {}, "只能": {},
	"多少": {}, "今天": {}, "图片": {}, "喜欢": {}, "好像": {}, "好看": {},
	"哈哈": {}, "哈哈哈": {}, "开始": {}, "小时": {}, "分钟": {}, "应该": {},
	"我要": {}, "时候": {}, "时间": {}, "消息": {}, "确实": {}, "聊天": {},
	"表情": {}, "觉得": {}, "需要": {}, "感觉": {}, "看看": {}, "看到": {},
	"群友": {}, "使用": {}, "可能": {}, "问题": {}, "这种": {}, "里面": {},
	"内容": {}, "用户": {}, "啊啊啊": {}, "东西": {},
}

// 英文停用词集合，对应 Python 版 _EN_STOP_WORDS。
var enStopWords = map[string]struct{}{
	"a": {}, "about": {}, "after": {}, "all": {}, "also": {}, "an": {},
	"and": {}, "any": {}, "are": {}, "as": {}, "at": {}, "be": {},
	"because": {}, "but": {}, "by": {}, "can": {}, "could": {}, "for": {},
	"from": {}, "had": {}, "has": {}, "have": {}, "how": {}, "if": {},
	"in": {}, "into": {}, "is": {}, "it": {}, "its": {}, "just": {},
	"may": {}, "more": {}, "not": {}, "of": {}, "on": {}, "or": {},
	"our": {}, "so": {}, "that": {}, "the": {}, "their": {}, "then": {},
	"there": {}, "this": {}, "to": {}, "was": {}, "we": {}, "were": {},
	"what": {}, "when": {}, "where": {}, "which": {}, "who": {}, "why": {},
	"will": {}, "with": {}, "would": {}, "you": {}, "your": {},
}

// isStopWord 判断是否为停用词。
func isStopWord(token string) bool {
	if _, ok := cnStopWords[token]; ok {
		return true
	}
	if _, ok := enStopWords[strings.ToLower(token)]; ok {
		return true
	}
	return false
}

// urlPattern 匹配 URL。
var urlPattern = regexp.MustCompile(`(?i)https?://\S+|www\.\S+`)

// cqPattern 匹配 CQ 码。
var cqPattern = regexp.MustCompile(`\[CQ:[^\]]+\]`)

// mentionPattern 匹配 @ 提及。
var mentionPattern = regexp.MustCompile(`@\S+`)

// cjkPattern 匹配单个 CJK 字符。
var cjkPattern = regexp.MustCompile(`[\x{4e00}-\x{9fff}]`)

// latinPattern 匹配字母。
var latinPattern = regexp.MustCompile(`[a-zA-Z]`)

// numericPattern 匹配纯数字/小数。
var numericPattern = regexp.MustCompile(`^[\d._+\-]+$`)

// punctOnlyPattern 匹配纯标点（Unicode 感知：CJK 字符是字母，不匹配）。
// 使用否定 lookahead 的替代方案：匹配不含任何字母或数字的字符串。
var punctOnlyPattern = regexp.MustCompile(`^[^0-9A-Za-z\p{L}\p{N}]+$`)

// techTermPattern 匹配技术术语（连续字母数字符号组合）。
var techTermPattern = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])([A-Za-z][A-Za-z0-9_+./#-]{1,})(?:[^A-Za-z0-9_]|$)`)

// removeNoise 移除 URL、CQ 码、@ 提及，对应 Python 版 _remove_tokenization_noise。
func removeNoise(text string) string {
	text = urlPattern.ReplaceAllString(text, " ")
	text = cqPattern.ReplaceAllString(text, " ")
	text = mentionPattern.ReplaceAllString(text, " ")
	return text
}

// containsCJK 判断是否包含 CJK 字符。
func containsCJK(s string) bool { return cjkPattern.MatchString(s) }

// countCJK 统计 CJK 字符数。
func countCJK(s string) int { return len(cjkPattern.FindAllString(s, -1)) }

// isMeaningful 判断 token 是否有意义，对应 Python 版 _is_meaningful_token。
func isMeaningful(token string) bool {
	if token == "" || isStopWord(token) {
		return false
	}
	if numericPattern.MatchString(token) || punctOnlyPattern.MatchString(token) {
		return false
	}
	if containsCJK(token) {
		return countCJK(token) >= 2
	}
	if latinPattern.MatchString(token) {
		return len(token) >= 2
	}
	return len(token) >= 2
}

// Tokenize 把文本切分为有意义的词项，对应 Python 版 _tokenize_meaningful_terms。
// CJK 部分按 bigram 切分，拉丁部分按词边界切分。
func Tokenize(text string) []string {
	cleaned := removeNoise(text)
	var terms []string
	seen := map[string]struct{}{}

	// CJK bigram + 拉丁单词切分。
	runes := []rune(cleaned)
	i := 0
	for i < len(runes) {
		r := runes[i]
		if unicode.Is(unicode.Han, r) {
			// 收集连续 CJK 字符。
			start := i
			for i < len(runes) && unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			cjkRunes := runes[start:i]
			// 生成 bigram；单个汉字不足以构成有意义 token。
			for j := 0; j+1 < len(cjkRunes); j++ {
				tok := string(cjkRunes[j : j+2])
				if isMeaningful(tok) {
					if _, ok := seen[tok]; !ok {
						terms = append(terms, tok)
						seen[tok] = struct{}{}
					}
				}
			}
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			// 收集连续拉丁字母/数字。
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '_' || runes[i] == '-' || runes[i] == '.' || runes[i] == '+' || runes[i] == '/' || runes[i] == '#') {
				i++
			}
			tok := strings.ToLower(strings.TrimSpace(string(runes[start:i])))
			if isMeaningful(tok) {
				if _, ok := seen[tok]; !ok {
					terms = append(terms, tok)
					seen[tok] = struct{}{}
				}
			}
			continue
		}
		i++
	}

	// 补充技术术语匹配。
	for _, m := range techTermPattern.FindAllStringSubmatch(cleaned, -1) {
		if len(m) >= 2 {
			tok := strings.ToLower(strings.TrimSpace(m[1]))
			if isMeaningful(tok) {
				if _, ok := seen[tok]; !ok {
					terms = append(terms, tok)
					seen[tok] = struct{}{}
				}
			}
		}
	}
	return terms
}

// iterPhrases 生成由相邻 token 拼接的短语，对应 Python 版 _iter_phrases。
func iterPhrases(tokens []string, maxSize int) []string {
	if maxSize < 2 {
		maxSize = 2
	}
	var phrases []string
	for size := 2; size <= maxSize; size++ {
		if len(tokens) < size {
			break
		}
		for i := 0; i+size <= len(tokens); i++ {
			chunk := tokens[i : i+size]
			phrase := joinPhrase(chunk)
			if isMeaningfulPhrase(phrase, chunk) {
				phrases = append(phrases, phrase)
			}
		}
	}
	return phrases
}

// joinPhrase 拼接短语；CJK 间无空格，混合时用空格。
func joinPhrase(tokens []string) string {
	allCJK := true
	for _, t := range tokens {
		if !containsCJK(t) || latinPattern.MatchString(t) {
			allCJK = false
			break
		}
	}
	if allCJK {
		return strings.Join(tokens, "")
	}
	return strings.Join(tokens, " ")
}

// isMeaningfulPhrase 判断短语是否有意义。
func isMeaningfulPhrase(phrase string, tokens []string) bool {
	if isStopWord(phrase) {
		return false
	}
	unique := map[string]struct{}{}
	for _, t := range tokens {
		unique[t] = struct{}{}
	}
	if len(unique) == 1 {
		return false
	}
	if containsCJK(phrase) {
		return countCJK(phrase) >= 4
	}
	for _, t := range tokens {
		if latinPattern.MatchString(t) {
			return true
		}
	}
	return false
}

// BuildFrequency 从文本列表构建词频统计，对应 Python 版 _build_message_word_frequency_terms。
func BuildFrequency(texts []string, limit int, minCount int) []WordFrequencyItem {
	if limit <= 0 {
		limit = 50
	}
	if minCount <= 0 {
		minCount = 2
	}
	wordCounter := map[string]int{}
	phraseCounter := map[string]int{}
	wordMessageCounter := map[string]int{}
	phraseMessageCounter := map[string]int{}
	messageCount := 0

	for _, text := range texts {
		if strings.TrimSpace(text) == "" {
			continue
		}
		messageCount++
		tokens := Tokenize(text)
		if len(tokens) == 0 {
			continue
		}
		phrases := iterPhrases(tokens, 3)
		for _, t := range tokens {
			wordCounter[t]++
		}
		for _, p := range phrases {
			phraseCounter[p]++
		}
		// 消息覆盖数：一条消息内同一词只计一次。
		wordSeen := map[string]struct{}{}
		for _, t := range tokens {
			if _, ok := wordSeen[t]; !ok {
				wordSeen[t] = struct{}{}
				wordMessageCounter[t]++
			}
		}
		phraseSeen := map[string]struct{}{}
		tokenSet := map[string]struct{}{}
		for _, t := range tokens {
			tokenSet[t] = struct{}{}
		}
		for _, p := range phrases {
			if _, isToken := tokenSet[p]; !isToken {
				if _, ok := phraseSeen[p]; !ok {
					phraseSeen[p] = struct{}{}
					phraseMessageCounter[p]++
				}
			}
		}
	}

	totalTermCount := 0
	for _, c := range wordCounter {
		totalTermCount += c
	}
	for _, c := range phraseCounter {
		totalTermCount += c
	}

	// 合并词与短语。
	merged := map[string]int{}
	mergedMessage := map[string]int{}
	for term, c := range wordCounter {
		merged[term] += c
		mergedMessage[term] += wordMessageCounter[term]
	}
	for term, c := range phraseCounter {
		merged[term] += c
		mergedMessage[term] += phraseMessageCounter[term]
	}

	items := make([]WordFrequencyItem, 0, len(merged))
	for term, count := range merged {
		if count < minCount {
			continue
		}
		mc := mergedMessage[term]
		freq := 0.0
		if totalTermCount > 0 {
			freq = float64(count) / float64(totalTermCount)
		}
		msgFreq := 0.0
		if messageCount > 0 {
			msgFreq = float64(mc) / float64(messageCount)
		}
		items = append(items, WordFrequencyItem{
			Term: term, Count: count, MessageCount: mc,
			Frequency: freq, MessageFrequency: msgFreq,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.MessageCount != b.MessageCount {
			return a.MessageCount > b.MessageCount
		}
		if len(a.Term) != len(b.Term) {
			return len(a.Term) > len(b.Term)
		}
		return a.Term < b.Term
	})
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}
