package retrieval

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBM25ScoringOrdering 验证 BM25 的排序由「查询与文档的匹配程度」驱动，
// 而不是由文档在语料中的先后顺序驱动。
//
// 具体覆盖两点：
//  1. 更相关的文档（命中更多查询词）排在前面；
//  2. 一个查询词都没命中的文档，其有效分为 0，
//     不会排在命中文档之前（而且根本不会进入结果集）。
//
// 用例是表驱动的：每条用例给出一组文档、查询与期望的 ID 顺序。
func TestBM25ScoringOrdering(t *testing.T) {
	tests := []struct {
		name string
		// docs 是语料，**按加入顺序排列**。
		docs []BM25Document
		// query 是检索词。
		query string
		// wantOrder 是期望的命中 ID 顺序（从高到低）。
		wantOrder []string
		// wantAbsent 是期望**不出现**在结果里的 ID。
		wantAbsent []string
	}{
		{
			name: "命中更多查询词的文档排在前面",
			docs: []BM25Document{
				// 故意把最相关的文档放在语料中间/末尾，
				// 确保排序不是由文档顺序决定的。
				{ID: "d1", Content: "cooking recipes pasta"},
				{ID: "d2", Content: "machine learning"},
				{ID: "d3", Content: "machine"},
				{ID: "d4", Content: "learning"},
			},
			query:     "machine learning",
			wantOrder: []string{"d2", "d3", "d4"},
			// d1 一个查询词都没命中，不应进入结果集。
			wantAbsent: []string{"d1"},
		},
		{
			name: "查询词重复出现提高排名",
			docs: []BM25Document{
				{ID: "low", Content: "alpha beta"},
				// 预分词里重复给出同一个词 → 词频更高 → 排名更靠前
				{ID: "high", Content: "gamma", Tokens: []string{"gamma", "gamma", "gamma"}},
			},
			query:      "gamma",
			wantOrder:  []string{"high"},
			wantAbsent: []string{"low"},
		},
		{
			name: "正文中重复出现查询词应提高相关性（自然分词路径）",
			docs: []BM25Document{
				// 两个文档的正文都只含 alpha，但 thrice 出现了三次。
				// BM25 的词频项应当让 thrice 排前面。
				{ID: "once", Content: "alpha"},
				{ID: "thrice", Content: "alpha alpha alpha"},
			},
			query:     "alpha",
			wantOrder: []string{"thrice", "once"},
		},
		{
			name: "完全无命中的文档不被返回",
			docs: []BM25Document{
				{ID: "a", Content: "sunflower rain"},
				{ID: "b", Content: "ocean mountain"},
			},
			query:      "nothingmatches",
			wantOrder:  nil,
			wantAbsent: []string{"a", "b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			idx := NewBM25Index(DefaultBM25Params())
			for _, doc := range tt.docs {
				idx.AddDocument(doc)
			}

			hits := idx.Search(tt.query, 10)

			// 命中文档的顺序必须与期望一致
			gotOrder := make([]string, 0, len(hits))
			for _, h := range hits {
				gotOrder = append(gotOrder, h.ID)
			}
			if len(tt.wantOrder) == 0 {
				assert.Empty(t, gotOrder, "无命中时不应返回任何结果")
			} else {
				require.GreaterOrEqual(t, len(gotOrder), len(tt.wantOrder),
					"命中数量不足，期望至少 %d 条，实际 %d 条", len(tt.wantOrder), len(gotOrder))
				assert.Equal(t, tt.wantOrder, gotOrder[:len(tt.wantOrder)],
					"命中顺序应与相关性顺序一致")
			}

			// 未命中的文档不得出现
			for _, absent := range tt.wantAbsent {
				for _, h := range hits {
					assert.NotEqual(t, absent, h.ID,
						"未命中任何查询词的文档 %q 不应出现在结果里", absent)
				}
			}

			// 命中项的分数必须为正（未命中的文档有效分为 0，
			// 因此不可能排在命中文档之前）。
			for _, h := range hits {
				assert.Greater(t, h.Score, 0.0, "命中项 %q 的分数应为正", h.ID)
			}
		})
	}
}

// TestBM25IdfAndLengthNormalization 验证 BM25 最著名的两个性质：
//
//	(a) IDF：出现在**很多**文档里的词，IDF 更低；出现在**很少**文档里的词，
//	    IDF 更高 —— 于是「稀有但有区分度的词」比「到处都是的词」更有分量。
//	(b) 长度归一化：命中同一个词时，**短文档**得分高于长文档 ——
//	    否则一篇啰嗦的长文会因为词多而挤掉更贴题的短文。
//
// 这两个性质在 bm25.go 里分别由 bm25IDF（IDF）与
// tfNorm 里的 (1-b+b*dl/avgDL)（长度归一化）实现；
// 本测试同时从「公式」与「端到端排序」两个层面把它们钉住。
func TestBM25IdfAndLengthNormalization(t *testing.T) {
	t.Run("IDF: 稀有词的 idf 高于常见词", func(t *testing.T) {
		// 表驱动：同一个 N 下，df 越大 idf 越小（且严格单调递减）。
		idfCases := []struct {
			name     string
			total    int
			docFreq  int
			wantLess bool // 与下一档比较时是否应更小
		}{
			{name: "df=1 极稀有", total: 10, docFreq: 1},
			{name: "df=3 较稀有", total: 10, docFreq: 3},
			{name: "df=5 一半", total: 10, docFreq: 5},
			{name: "df=8 常见", total: 10, docFreq: 8},
			{name: "df=10 到处都是", total: 10, docFreq: 10},
		}
		for i := 0; i+1 < len(idfCases); i++ {
			cur := idfCases[i]
			next := idfCases[i+1]
			curIDF := bm25IDF(cur.total, cur.docFreq)
			nextIDF := bm25IDF(next.total, next.docFreq)
			assert.Greater(t, curIDF, nextIDF,
				"df=%d 的 idf 应高于 df=%d 的 idf", cur.docFreq, next.docFreq)
		}

		// 直接比较两个极端：df=1 的稀有词 vs df=8 的常见词。
		rareIDF := bm25IDF(10, 1)
		commonIDF := bm25IDF(10, 8)
		assert.Greater(t, rareIDF, commonIDF,
			"稀有词的 idf 应高于常见词的 idf")

		// 端到端：同时含稀有词与常见词的文档，应排在只含常见词的文档之前。
		idx := NewBM25Index(DefaultBM25Params())
		// d1~d8 都含 "common"，只有 d9 含 "rare"。
		for i := 1; i <= 8; i++ {
			idx.AddDocument(BM25Document{
				ID:      "common" + string(rune('a'+i-1)),
				Content: "common filler" + string(rune('a'+i-1)),
			})
		}
		idx.AddDocument(BM25Document{ID: "both", Content: "common rare"})
		idx.AddDocument(BM25Document{ID: "onlycommon", Content: "common"})

		hits := idx.Search("common rare", 20)
		require.NotEmpty(t, hits)

		scoreByID := make(map[string]float64, len(hits))
		for _, h := range hits {
			scoreByID[h.ID] = h.Score
		}
		require.Contains(t, scoreByID, "both")
		require.Contains(t, scoreByID, "onlycommon")
		assert.Greater(t, scoreByID["both"], scoreByID["onlycommon"],
			"含稀有区分词的文档应排在只含常见词的文档之前")
	})

	t.Run("长度归一化: 同词命中时短文档得分更高", func(t *testing.T) {
		idx := NewBM25Index(DefaultBM25Params())
		// short 只含一个词；long 含 11 个词但同样命中 alpha。
		idx.AddDocument(BM25Document{ID: "long", Content: "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda"})
		idx.AddDocument(BM25Document{ID: "short", Content: "alpha"})

		hits := idx.Search("alpha", 10)
		require.Len(t, hits, 2)

		scoreByID := make(map[string]float64, len(hits))
		for _, h := range hits {
			scoreByID[h.ID] = h.Score
		}
		assert.Greater(t, scoreByID["short"], scoreByID["long"],
			"命中同一个词时，短文档的分数应高于长文档（长度归一化）")

		// 再验一遍「长文档在语料末尾」也不影响结论（排序不由文档顺序决定）。
		idx2 := NewBM25Index(DefaultBM25Params())
		idx2.AddDocument(BM25Document{ID: "short", Content: "alpha"})
		idx2.AddDocument(BM25Document{ID: "long", Content: "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda"})
		hits2 := idx2.Search("alpha", 10)
		require.Len(t, hits2, 2)
		scoreByID2 := make(map[string]float64, len(hits2))
		for _, h := range hits2 {
			scoreByID2[h.ID] = h.Score
		}
		assert.Greater(t, scoreByID2["short"], scoreByID2["long"],
			"文档加入顺序不应影响长度归一化的结论")
	})
}
