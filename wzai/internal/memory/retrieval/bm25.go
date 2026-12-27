// Package retrieval 实现双路检索：向量语义检索 + 稀疏 BM25/FTS 检索，
// 通过 RRF 融合与 PageRank 图扩展增强结果质量。
//
// 对应 Python 版 A_memorix/core/retrieval：
//   - sparse_bm25.py：FTS5 + BM25 稀疏检索适配层；
//   - dual_path.py：双路检索器（段落 + 关系），融合与排序；
//   - pagerank.py：Personalized PageRank 图重排序；
//   - threshold.py：动态阈值过滤（百分位数/标准差/跳变检测/自适应）；
//   - score_calibration.py：多通道分数校准与融合。
package retrieval

import (
	"math"
	"sort"
)

// BM25Params 是 BM25 算法的可调参数。
//
// 对应 Python 版 FTS5 内置 bm25() 函数使用的参数（k1=1.5, b=0.75）。
type BM25Params struct {
	K1 float64
	B  float64
}

// DefaultBM25Params 返回标准 BM25 参数。
func DefaultBM25Params() BM25Params {
	return BM25Params{K1: 1.5, B: 0.75}
}

// BM25Document 是一篇待检索文档。
type BM25Document struct {
	ID      string
	Content string
	Tokens  []string // 预分词结果
}

// BM25Index 是内存中的 BM25 倒排索引。
//
// 对应 Python 版 _fallback_substring_search 中的相对分计算逻辑，
// 但实现了完整的 BM25 公式而非简单覆盖率。
type BM25Index struct {
	params    BM25Params
	documents []BM25Document
	docFreq   map[string]int // term -> 文档频率
	docLen    []int          // 每篇文档长度
	avgDL     float64        // 平均文档长度
	totalDocs int
}

// NewBM25Index 创建空的 BM25 索引。
func NewBM25Index(params BM25Params) *BM25Index {
	return &BM25Index{
		params:  params,
		docFreq: make(map[string]int),
	}
}

// AddDocument 添加一篇文档到索引。
func (idx *BM25Index) AddDocument(doc BM25Document) {
	if len(doc.Tokens) == 0 {
		doc.Tokens = tokenize(doc.Content)
	}
	idx.documents = append(idx.documents, doc)
	idx.docLen = append(idx.docLen, len(doc.Tokens))
	idx.totalDocs++

	// 更新文档频率
	//
	// 注意：df 是「包含该词的**文档数**」，
	// 所以同一篇文档里该词出现多次只算一次（用 seen 去重）。
	seen := make(map[string]bool)
	for _, token := range doc.Tokens {
		if !seen[token] {
			idx.docFreq[token]++
			seen[token] = true
		}
	}

	// 重新计算平均文档长度
	total := 0
	for _, l := range idx.docLen {
		total += l
	}
	idx.avgDL = float64(total) / float64(idx.totalDocs)
}

// Search 执行 BM25 检索，返回按相关性降序排列的结果。
func (idx *BM25Index) Search(query string, k int) []BM25Hit {
	if idx.totalDocs == 0 {
		return nil
	}
	// 查询词去重：经典 BM25 不计查询词频，
	// 同一个词在查询里重复出现不应放大它的贡献。
	queryTokens := uniqueTokens(tokenize(query))
	if len(queryTokens) == 0 {
		return nil
	}
	if k <= 0 {
		k = 20
	}

	hits := make([]BM25Hit, 0, idx.totalDocs)
	k1 := idx.params.K1
	b := idx.params.B

	for i, doc := range idx.documents {
		score := 0.0
		tfMap := make(map[string]int)
		for _, token := range doc.Tokens {
			tfMap[token]++
		}

		for _, queryToken := range queryTokens {
			tf := tfMap[queryToken]
			if tf == 0 {
				continue
			}
			df := idx.docFreq[queryToken]
			idf := bm25IDF(idx.totalDocs, df)
			dl := float64(idx.docLen[i])
			tfNorm := (float64(tf) * (k1 + 1)) / (float64(tf) + k1*(1-b+b*dl/math.Max(idx.avgDL, 1e-12)))
			score += idf * tfNorm
		}

		if score > 0 {
			hits = append(hits, BM25Hit{
				ID:      doc.ID,
				Content: doc.Content,
				Score:   score,
			})
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score == hits[j].Score {
			return hits[i].ID < hits[j].ID
		}
		return hits[i].Score > hits[j].Score
	})

	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

// BM25Hit 是一次 BM25 检索命中。
type BM25Hit struct {
	ID      string
	Content string
	Score   float64
}

// bm25IDF 计算 BM25 的 IDF 值。
//
// 公式: idf = ln((N - df + 0.5) / (df + 0.5) + 1)
// 这是 BM25+ 变体，保证 IDF 非负。
func bm25IDF(totalDocs, docFreq int) float64 {
	n := float64(totalDocs)
	df := float64(docFreq)
	return math.Log((n-df+0.5)/(df+0.5) + 1.0)
}

// tokenize 是 BM25 索引/查询用的分词。
//
// 分词规则集中在 tokenize.go（与 store 侧的 FTS5 索引口径共用同一套），
// 这里只是转调 —— 避免两条检索路径各写一份分词器而逐渐漂移。
//
// 注意：这里**保留重复 token**（同一个词出现几次就产出几次），
// 而不是像「词集合」那样去重。原因是 BM25 的两个量都建立在 token 序列之上：
//   - 词频 tf：Search 用 doc.Tokens 统计同一个词出现了几次；
//   - 文档长度 dl：AddDocument 用 len(doc.Tokens) 作为文档长度。
//
// 如果在这里去重，tf 恒等于 1（词频项完全失效，
// 「一个词出现三次」与「出现一次」的文档得分完全相同），
// dl 也变成「不同词的数量」而不是文档真实长度。
//
// 查询侧的去重放在 Search 里单独做（经典 BM25 不计查询词频）。
func tokenize(text string) []string {
	return Tokenize(text)
}

// uniqueTokens 对 token 列表去重（保留首次出现的顺序）。
//
// 用于查询侧：经典 BM25 不计查询词频，
// 同一个查询词重复出现不应让该词的贡献被放大多次。
func uniqueTokens(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if seen[token] {
			continue
		}
		seen[token] = true
		out = append(out, token)
	}
	return out
}
