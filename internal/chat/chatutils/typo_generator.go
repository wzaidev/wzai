package chatutils

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// TypoConfig 是错别字生成参数。
//
// 对应 Python：ChineseTypoGenerator.__init__ 的参数。
type TypoConfig struct {
	ErrorRate       float64 // 单字替换概率
	MinFreq         float64 // 最小字频阈值
	ToneErrorRate   float64 // 声调错误概率
	WordReplaceRate float64 // 整词替换概率
	MaxFreqDiff     float64 // 最大允许的频率差异
}

// DefaultTypoConfig 返回与 Python 主流程一致的默认参数。
func DefaultTypoConfig() TypoConfig {
	return TypoConfig{
		ErrorRate:       0.007,
		MinFreq:         0,
		ToneErrorRate:   0.001,
		WordReplaceRate: 0.003,
		MaxFreqDiff:     200,
	}
}

// TypoData 是错别字生成所需的语言数据。
//
// Python 版由 pypinyin（拼音）与 jieba（词典/词频）提供；
// Go 版把这些数据显式化，支持从 depends-data 下的 JSON 装载，
// 并保留一份内置常用字表作为兜底。
type TypoData struct {
	// PinyinDict 是 带声调数字拼音 -> 同音字列表，例如 "shi4" -> ["是","事","市"]。
	PinyinDict map[string][]string
	// CharFrequency 是汉字频率（已归一化到 0-1000）。
	CharFrequency map[string]float64
	// WordFrequency 是词频；为空时退化为逐字分词。
	WordFrequency map[string]float64
}

// TypoInfo 是一条错别字替换记录。
//
// 对应 Python typo_info 元组 (orig, typo, orig_py, typo_py, orig_freq, typo_freq)。
type TypoInfo struct {
	Original       string
	Typo           string
	OriginalPinyin string
	TypoPinyin     string
	OriginalFreq   float64
	TypoFreq       float64
}

// ChineseTypoGenerator 基于拼音与字频生成中文错别字。
//
// 对应 Python：src/chat/utils/typo_generator.py 的 ChineseTypoGenerator。
type ChineseTypoGenerator struct {
	cfg        TypoConfig
	data       *TypoData
	charPinyin map[string]string
	randFloat  Float64Source
	maxCombo   int
}

// NewChineseTypoGenerator 创建生成器。
//
// randFloat 为 nil 时使用全局随机源；data 为 nil 时使用 DefaultTypoData。
func NewChineseTypoGenerator(cfg TypoConfig, data *TypoData, randFloat Float64Source) *ChineseTypoGenerator {
	if data == nil {
		data = DefaultTypoData()
	}
	charPinyin := make(map[string]string, len(data.CharFrequency))
	// 反向索引：同音字列表 -> 单字拼音。若一个字有多个读音，保留首个（与 pypinyin 默认读音一致）。
	for py, chars := range data.PinyinDict {
		for _, ch := range chars {
			if _, ok := charPinyin[ch]; !ok {
				charPinyin[ch] = py
			}
		}
	}
	return &ChineseTypoGenerator{
		cfg:        cfg,
		data:       data,
		charPinyin: charPinyin,
		randFloat:  randFloat,
		maxCombo:   4096,
	}
}

// IsChineseChar 判断是否为汉字。
//
// 对应 Python：ChineseTypoGenerator._is_chinese_char。
func IsChineseChar(r rune) bool { return r >= '\u4e00' && r <= '\u9fff' }

// CreateTypoSentence 创建包含同音字错误的句子。
//
// 对应 Python：create_typo_sentence。返回错字版文本与随机纠正建议；
// 没有生成纠正建议时第二个返回值为空字符串。
func (g *ChineseTypoGenerator) CreateTypoSentence(sentence string) (string, string) {
	text, correction, _ := g.CreateTypoSentenceWithInfo(sentence)
	return text, correction
}

// CreateTypoSentenceWithInfo 与 CreateTypoSentence 相同，但额外返回替换明细。
func (g *ChineseTypoGenerator) CreateTypoSentenceWithInfo(sentence string) (string, string, []TypoInfo) {
	words := g.segment(sentence)
	result := make([]string, 0, len(words))
	infos := make([]TypoInfo, 0)
	wordTypos := make([][2]string, 0)
	charTypos := make([][2]string, 0)

	for _, word := range words {
		wordRunes := []rune(word)
		if !containsChinese(wordRunes) {
			result = append(result, word)
			continue
		}
		wordPinyin := g.wordPinyin(word)

		// 尝试整词替换。
		if len(wordRunes) > 1 && randomFloat(g.randFloat) < g.cfg.WordReplaceRate {
			if homophones := g.wordHomophones(word); len(homophones) > 0 {
				typoWord := homophones[int(randomFloat(g.randFloat)*float64(len(homophones)))%len(homophones)]
				origFreq := g.averageCharFrequency(word)
				typoFreq := g.averageCharFrequency(typoWord)
				infos = append(infos, TypoInfo{
					Original:       word,
					Typo:           typoWord,
					OriginalPinyin: strings.Join(wordPinyin, " "),
					TypoPinyin:     strings.Join(g.wordPinyin(typoWord), " "),
					OriginalFreq:   origFreq,
					TypoFreq:       typoFreq,
				})
				wordTypos = append(wordTypos, [2]string{typoWord, word})
				result = append(result, typoWord)
				continue
			}
		}

		if len(wordRunes) == 1 {
			char := word
			py := ""
			if len(wordPinyin) > 0 {
				py = wordPinyin[0]
			}
			if randomFloat(g.randFloat) < g.cfg.ErrorRate {
				if similar := g.similarFrequencyChars(char, py); len(similar) > 0 {
					typoChar := similar[int(randomFloat(g.randFloat)*float64(len(similar)))%len(similar)]
					origFreq := g.data.CharFrequency[char]
					typoFreq := g.data.CharFrequency[typoChar]
					if randomFloat(g.randFloat) < g.calculateReplacementProbability(origFreq, typoFreq) {
						infos = append(infos, TypoInfo{
							Original:       char,
							Typo:           typoChar,
							OriginalPinyin: py,
							TypoPinyin:     g.charPinyin[typoChar],
							OriginalFreq:   origFreq,
							TypoFreq:       typoFreq,
						})
						charTypos = append(charTypos, [2]string{typoChar, char})
						result = append(result, typoChar)
						continue
					}
				}
			}
			result = append(result, char)
			continue
		}

		// 多字词内部逐字替换，替换概率随词长衰减。
		wordResult := make([]string, 0, len(wordRunes))
		wordErrorRate := g.cfg.ErrorRate * math.Pow(0.7, float64(len(wordRunes)-1))
		for idx, char := range wordRunes {
			py := ""
			if idx < len(wordPinyin) {
				py = wordPinyin[idx]
			}
			if randomFloat(g.randFloat) < wordErrorRate {
				if similar := g.similarFrequencyChars(string(char), py); len(similar) > 0 {
					typoChar := similar[int(randomFloat(g.randFloat)*float64(len(similar)))%len(similar)]
					origFreq := g.data.CharFrequency[string(char)]
					typoFreq := g.data.CharFrequency[typoChar]
					if randomFloat(g.randFloat) < g.calculateReplacementProbability(origFreq, typoFreq) {
						infos = append(infos, TypoInfo{
							Original:       string(char),
							Typo:           typoChar,
							OriginalPinyin: py,
							TypoPinyin:     g.charPinyin[typoChar],
							OriginalFreq:   origFreq,
							TypoFreq:       typoFreq,
						})
						charTypos = append(charTypos, [2]string{typoChar, string(char)})
						wordResult = append(wordResult, typoChar)
						continue
					}
				}
			}
			wordResult = append(wordResult, string(char))
		}
		result = append(result, strings.Join(wordResult, ""))
	}

	// 50% 概率返回纠正建议；优先词语错误，其次单字错误。
	correction := ""
	if randomFloat(g.randFloat) < 0.5 {
		if len(wordTypos) > 0 {
			pair := wordTypos[int(randomFloat(g.randFloat)*float64(len(wordTypos)))%len(wordTypos)]
			correction = pair[1]
		} else if len(charTypos) > 0 {
			pair := charTypos[int(randomFloat(g.randFloat)*float64(len(charTypos)))%len(charTypos)]
			correction = pair[1]
		}
	}
	return strings.Join(result, ""), correction, infos
}

// FormatTypoInfo 格式化错别字信息。
//
// 对应 Python：format_typo_info。
func FormatTypoInfo(infos []TypoInfo) string {
	if len(infos) == 0 {
		return "未生成错别字"
	}
	lines := make([]string, 0, len(infos))
	for _, info := range infos {
		errorType := "同音字替换"
		if strings.Contains(info.OriginalPinyin, " ") {
			errorType = "整词替换"
		} else if len(info.OriginalPinyin) > 0 && len(info.TypoPinyin) > 0 &&
			info.OriginalPinyin[:len(info.OriginalPinyin)-1] == info.TypoPinyin[:len(info.TypoPinyin)-1] &&
			info.OriginalPinyin[len(info.OriginalPinyin)-1] != info.TypoPinyin[len(info.TypoPinyin)-1] {
			errorType = "声调错误"
		}
		lines = append(lines, "原文："+info.Original+"("+info.OriginalPinyin+")"+
			" [频率："+formatFloat(info.OriginalFreq)+"] -> "+
			"替换："+info.Typo+"("+info.TypoPinyin+")"+
			" [频率："+formatFloat(info.TypoFreq)+"] ["+errorType+"]")
	}
	return strings.Join(lines, "\n")
}

// SetParams 设置参数。
//
// 对应 Python：set_params。未知参数会被忽略（Python 仅打印警告）。
func (g *ChineseTypoGenerator) SetParams(cfg TypoConfig) { g.cfg = cfg }

// segment 使用词典最长匹配分词；没有词频数据时退化为单字切分。
func (g *ChineseTypoGenerator) segment(sentence string) []string {
	runes := []rune(sentence)
	if len(runes) == 0 {
		return nil
	}
	words := make([]string, 0, len(runes))
	useDict := len(g.data.WordFrequency) > 0
	const maxWordLen = 8

	var pending []rune
	flush := func() {
		if len(pending) > 0 {
			words = append(words, string(pending))
			pending = pending[:0]
		}
	}

	for i := 0; i < len(runes); {
		if !IsChineseChar(runes[i]) {
			pending = append(pending, runes[i])
			i++
			continue
		}
		flush()
		matched := false
		if useDict {
			maxLen := maxWordLen
			if len(runes)-i < maxLen {
				maxLen = len(runes) - i
			}
			for l := maxLen; l >= 2; l-- {
				candidate := string(runes[i : i+l])
				if _, ok := g.data.WordFrequency[candidate]; ok {
					words = append(words, candidate)
					i += l
					matched = true
					break
				}
			}
		}
		if !matched {
			words = append(words, string(runes[i]))
			i++
		}
	}
	flush()
	return words
}

func containsChinese(runes []rune) bool {
	for _, r := range runes {
		if IsChineseChar(r) {
			return true
		}
	}
	return false
}

// wordPinyin 返回词语中每个字的拼音；缺失的字返回空字符串。
func (g *ChineseTypoGenerator) wordPinyin(word string) []string {
	runes := []rune(word)
	out := make([]string, 0, len(runes))
	for _, r := range runes {
		out = append(out, g.charPinyin[string(r)])
	}
	return out
}

func (g *ChineseTypoGenerator) averageCharFrequency(word string) float64 {
	runes := []rune(word)
	if len(runes) == 0 {
		return 0
	}
	total := 0.0
	for _, r := range runes {
		total += g.data.CharFrequency[string(r)]
	}
	return total / float64(len(runes))
}

// similarTonePinyin 获取相似声调的拼音。
//
// 对应 Python：_get_similar_tone_pinyin。
func (g *ChineseTypoGenerator) similarTonePinyin(py string) string {
	if py == "" {
		return py
	}
	last := py[len(py)-1]
	if last < '0' || last > '9' {
		return py + "1"
	}
	base := py[:len(py)-1]
	tone := int(last - '0')
	possible := []int{1, 2, 3, 4}
	if tone < 1 || tone > 4 {
		idx := int(randomFloat(g.randFloat) * 4)
		if idx > 3 {
			idx = 3
		}
		return base + string(rune('0'+possible[idx]))
	}
	remaining := make([]int, 0, 3)
	for _, t := range possible {
		if t != tone {
			remaining = append(remaining, t)
		}
	}
	idx := int(randomFloat(g.randFloat) * float64(len(remaining)))
	if idx >= len(remaining) {
		idx = len(remaining) - 1
	}
	return base + string(rune('0'+remaining[idx]))
}

// calculateReplacementProbability 根据频率差计算替换概率。
//
// 对应 Python：_calculate_replacement_probability。
func (g *ChineseTypoGenerator) calculateReplacementProbability(origFreq, targetFreq float64) float64 {
	if targetFreq > origFreq {
		return 1.0
	}
	diff := origFreq - targetFreq
	if g.cfg.MaxFreqDiff <= 0 {
		return 1.0
	}
	if diff > g.cfg.MaxFreqDiff {
		return 0.0
	}
	return math.Exp(-3 * diff / g.cfg.MaxFreqDiff)
}

// similarFrequencyChars 获取与给定字频率相近的同音字。
//
// 对应 Python：_get_similar_frequency_chars。
func (g *ChineseTypoGenerator) similarFrequencyChars(char, py string) []string {
	homophones := make([]string, 0)
	if randomFloat(g.randFloat) < g.cfg.ToneErrorRate {
		homophones = append(homophones, g.data.PinyinDict[g.similarTonePinyin(py)]...)
	}
	homophones = append(homophones, g.data.PinyinDict[py]...)
	if len(homophones) == 0 {
		return nil
	}

	origFreq := g.data.CharFrequency[char]
	type candidate struct {
		char string
		prob float64
	}
	candidates := make([]candidate, 0, len(homophones))
	for _, h := range homophones {
		if h == char {
			continue
		}
		freq := g.data.CharFrequency[h]
		if freq < g.cfg.MinFreq {
			continue
		}
		if prob := g.calculateReplacementProbability(origFreq, freq); prob > 0 {
			candidates = append(candidates, candidate{char: h, prob: prob})
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].prob > candidates[j].prob })
	limit := 5
	if len(candidates) < limit {
		limit = len(candidates)
	}
	out := make([]string, 0, limit)
	for _, c := range candidates[:limit] {
		out = append(out, c.char)
	}
	return out
}

// wordHomophones 获取整个词的同音词，只返回高频的有意义词语。
//
// 对应 Python：_get_word_homophones。
func (g *ChineseTypoGenerator) wordHomophones(word string) []string {
	runes := []rune(word)
	if len(runes) == 1 {
		return nil
	}
	wordPinyin := g.wordPinyin(word)
	candidates := make([][]string, 0, len(wordPinyin))
	for _, py := range wordPinyin {
		chars := g.data.PinyinDict[py]
		if len(chars) == 0 {
			return nil
		}
		candidates = append(candidates, chars)
	}

	originalWordFreq := g.data.WordFrequency[word]
	minWordFreq := originalWordFreq * 0.1
	type scored struct {
		word  string
		score float64
	}
	homophones := make([]scored, 0)
	comboCount := 0

	var build func(pos int, buf []string)
	build = func(pos int, buf []string) {
		if comboCount > g.maxCombo {
			return
		}
		if pos == len(candidates) {
			comboCount++
			newWord := strings.Join(buf, "")
			if newWord == word {
				return
			}
			newWordFreq := g.data.WordFrequency[newWord]
			if newWordFreq <= 0 || newWordFreq < minWordFreq {
				return
			}
			charAvgFreq := g.averageCharFrequency(newWord)
			combinedScore := newWordFreq*0.7 + charAvgFreq*0.3
			if combinedScore >= g.cfg.MinFreq {
				homophones = append(homophones, scored{word: newWord, score: combinedScore})
			}
			return
		}
		for _, ch := range candidates[pos] {
			build(pos+1, append(buf, ch))
		}
	}
	build(0, make([]string, 0, len(candidates)))

	sort.SliceStable(homophones, func(i, j int) bool { return homophones[i].score > homophones[j].score })
	limit := 5
	if len(homophones) < limit {
		limit = len(homophones)
	}
	out := make([]string, 0, limit)
	for _, h := range homophones[:limit] {
		out = append(out, h.word)
	}
	return out
}

func formatFloat(v float64) string {
	// 保留两位小数，避免 fmt 引入额外依赖语义差异。
	if v == float64(int64(v)) {
		return itoa(int(v))
	}
	scaled := math.Round(v*100) / 100
	whole := int64(scaled)
	frac := int64(math.Round((scaled - float64(whole)) * 100))
	if frac < 0 {
		frac = -frac
	}
	if frac < 10 {
		return itoa(int(whole)) + ".0" + itoa(int(frac))
	}
	return itoa(int(whole)) + "." + itoa(int(frac))
}

// isChineseWord 判断字符串是否全部由汉字组成（供调用方判断词级替换）。
func isChineseWord(word string) bool {
	for _, r := range word {
		if !unicode.Is(unicode.Han, r) {
			return false
		}
	}
	return true
}
