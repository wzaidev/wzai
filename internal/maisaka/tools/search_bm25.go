package tools

// deferred 工具检索的 BM25 相关度排序。
//
// 对齐 Hermes tools/tool_search_catalog.py：
//   - BM25 评分 + 精确名称优先；
//   - 最高 IDF 的查询词作为“意图词”闸门；
//   - 长查询至少匹配一半可回答词，避免只共享一个常见词的假命中；
//   - 注册顺序只作为同分稳定排序，不再决定相关度。

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

const (
	bm25K1 = 1.5
	bm25B  = 0.75
	// minAnswerableTermsForCoverage 以下只要求意图词，避免短查询被过度收紧。
	minAnswerableTermsForCoverage = 4
	// minQueryTermCoverage 是长查询的最小可回答词覆盖率。
	minQueryTermCoverage = 0.5
)

// searchDocument 是一个 deferred 工具的可检索文档。
type searchDocument struct {
	spec   Spec
	tokens []string
}

// tokenizeSearchText 按 Unicode 字母/数字切词；下划线是分隔符。
// 这样 `mcp_search_docs` 能拆出 search/docs，与 Hermes 的 [A-Za-z0-9]+ 语义对齐。
// CJK 文本没有空格词边界，这里退化为单字 token，让“天气”能命中
// “查询指定城市的天气”；不引入重型分词依赖。
func tokenizeSearchText(text string) []string {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return nil
	}
	var out []string
	var current strings.Builder
	flush := func() {
		if current.Len() == 0 {
			return
		}
		out = append(out, current.String())
		current.Reset()
	}
	for _, r := range text {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			flush()
			out = append(out, string(r))
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			current.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// buildSearchDocuments 构造检索文档并统计 document frequency。
func buildSearchDocuments(specs []Spec) ([]searchDocument, map[string]int) {
	docs := make([]searchDocument, 0, len(specs))
	df := make(map[string]int)
	for _, spec := range specs {
		tokens := tokenizeSearchText(strings.Join([]string{
			spec.Name, spec.Description, spec.ProviderName, spec.ProviderType,
		}, " "))
		docs = append(docs, searchDocument{spec: spec, tokens: tokens})
		for _, token := range uniqueStrings(tokens) {
			df[token]++
		}
	}
	return docs, df
}

// bm25Score 计算一个查询对一个文档的 BM25 得分。
func bm25Score(query []string, doc searchDocument, avgDL float64, df map[string]int, nDocs int) float64 {
	if nDocs == 0 {
		return 0
	}
	termFreq := make(map[string]int, len(doc.tokens))
	for _, token := range doc.tokens {
		termFreq[token]++
	}
	score := 0.0
	for _, token := range query {
		freq, tf := df[token], termFreq[token]
		if freq == 0 || tf == 0 {
			continue
		}
		idf := math.Log(1 + (float64(nDocs-freq)+0.5)/(float64(freq)+0.5))
		dl := float64(len(doc.tokens))
		if avgDL <= 0 {
			avgDL = 1
		}
		score += idf * float64(tf) * (bm25K1 + 1) /
			(float64(tf) + bm25K1*(1-bm25B+bm25B*dl/avgDL))
	}
	return score
}

// searchSpecsByBM25 对 deferred 工具做意图词准入与 BM25 排序。
func searchSpecsByBM25(specs []Spec, query string, limit int) []Spec {
	query = strings.TrimSpace(query)
	if query == "" || limit == 0 {
		// 保留既有目录浏览与“不限量”语义；真正的检索由 ParseToolSearchArgs 保证非空。
		return specs
	}
	docs, df := buildSearchDocuments(specs)
	queryTokens := tokenizeSearchText(query)
	if len(docs) == 0 || len(queryTokens) == 0 {
		return nil
	}

	// 最高 IDF 的词承载本次意图；df=0 的词自然得到最大 IDF，因此
	// 查询里任何未知意图词都会让结果为空，而不是返回一堆碰巧同词的文档。
	gate := ""
	gateIDF := math.Inf(-1)
	for _, token := range queryTokens {
		freq := df[token]
		idf := math.Log(1 + (float64(len(docs)-freq)+0.5)/(float64(freq)+0.5))
		if idf > gateIDF {
			gate, gateIDF = token, idf
		}
	}

	answerable := make(map[string]struct{}, len(queryTokens))
	for _, token := range uniqueStrings(queryTokens) {
		if df[token] > 0 {
			answerable[token] = struct{}{}
		}
	}
	required := 1
	if len(answerable) >= minAnswerableTermsForCoverage {
		required = int(math.Ceil(float64(len(answerable)) * minQueryTermCoverage))
	}
	avgDL := 0.0
	for _, doc := range docs {
		avgDL += float64(len(doc.tokens))
	}
	avgDL /= math.Max(float64(len(docs)), 1)

	exactName := strings.ToLower(query)
	type scoredDoc struct {
		spec  Spec
		score float64
	}
	scored := make([]scoredDoc, 0, len(docs))
	for _, doc := range docs {
		name := strings.ToLower(doc.spec.Name)
		if name == exactName {
			scored = append(scored, scoredDoc{spec: doc.spec, score: math.Inf(1)})
			continue
		}
		tokenSet := make(map[string]struct{}, len(doc.tokens))
		for _, token := range doc.tokens {
			tokenSet[token] = struct{}{}
		}
		if _, ok := tokenSet[gate]; !ok {
			continue
		}
		matched := 0
		for token := range answerable {
			if _, ok := tokenSet[token]; ok {
				matched++
			}
		}
		if matched < required {
			continue
		}
		scored = append(scored, scoredDoc{
			spec:  doc.spec,
			score: bm25Score(queryTokens, doc, avgDL, df, len(docs)),
		})
	}
	// Stable sort keeps registration order only when scores truly tie.
	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})
	out := make([]Spec, 0, len(scored))
	for _, item := range scored {
		out = append(out, item.spec)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// uniqueStrings 去重但保留第一次出现的顺序。
func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}
