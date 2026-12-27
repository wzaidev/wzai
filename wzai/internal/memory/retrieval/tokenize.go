package retrieval

// tokenize.go —— 记忆检索的**规范分词器**。
//
// ## 为什么要有「一个」规范分词器
//
// 记忆检索有两条实现路径：
//
//   - FTS5 路径：把预分词的文本写进 SQLite 的 FTS5 虚拟表，由 SQLite 分词；
//   - in-Go 倒排索引路径（FTS5 不可用时的 fallback）：在 Go 里维护倒排索引。
//
// 两条路径是同一个功能的两种实现，必须对同一个查询给出**同一个结果集** ——
// 否则「今天能用 FTS5、明天 SQLite 升级失败」就会让检索行为突变。
//
// 所以索引侧与查询侧必须共用**同一套**分词规则。
// 以前两边各写一份（store.TokenizeForFTS 与本文件的 tokenize），
// 迟早会漂移 —— 现在统一到这里。
//
// ## 分词规则（对齐 Hermes native/fts5_cjk 的 cjk_unicode61 语义）
//
//   - 英文/数字：按 [a-z0-9]+ 切。**下划线是分隔符**（与 SQLite 的 unicode61 一致：
//     unicode61 把 "foo_bar" 切成 "foo" 与 "bar"）；
//   - CJK 连续段（run）：长度 ≥2 时产出**重叠 bigram**
//     （「数据库」→「数据」「据库」）；长度 =1 时产出 **unigram**（「库」→「库」）；
//   - 其余字符（标点、空格等）：分隔符。
//
// ## 为什么 CJK 用 bigram 而不是整段
//
// SQLite 的 unicode61 分词器把一整串中文当成**一个** token
// （「数据库迁移到新版本」是一个 token），没法做子串检索。
// bigram 化之后，「数据库」这类查询就能命中长中文串里的任意子串，
// 而且**不需要**引入 Hermes 那样的 C 扩展 —— 我们的驱动是纯 Go 的
// modernc.org/sqlite，没有 load_extension，装不了 .so/.dll。

import (
	"strings"
)

// Segment 是一个分词片段。
//
// 一个片段要么是**英文/数字词**（Tokens 恰好一个），
// 要么是**一段连续的 CJK**（Tokens 是它的重叠 bigram，或单字 unigram）。
type Segment struct {
	// Text 是片段原文（已小写）。
	Text string
	// Tokens 是该片段产出的 token。
	Tokens []string
	// IsCJK 表示这是 CJK 连续段（而不是英文/数字词）。
	IsCJK bool
}

// Group 是一组必须**同时出现**的 token（AND 语义）。
//
// 分组的意义：CJK 的 bigram 来自**同一个连续段**，
// 所以它们必须一起出现才算命中；而不同的片段之间是 OR 关系
// （「数据库 迁移」命中任一即可）。
type Group struct {
	// Text 是片段原文（CJK 组用它做子串判定）。
	Text string
	// Tokens 是组内 token（必须全部出现）。
	Tokens []string
	// IsCJK 表示这是 CJK 组。
	IsCJK bool
}

// SegmentText 把文本切成片段（英文/数字词与 CJK 连续段）。
//
// 片段顺序与原文顺序一致 —— 查询侧的 phrase 语义依赖这一点。
func SegmentText(text string) []Segment {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return nil
	}

	var segs []Segment
	var word strings.Builder
	var cjk strings.Builder

	flushWord := func() {
		if word.Len() == 0 {
			return
		}
		w := word.String()
		word.Reset()
		segs = append(segs, Segment{Text: w, Tokens: []string{w}})
	}
	flushCJK := func() {
		if cjk.Len() == 0 {
			return
		}
		run := cjk.String()
		cjk.Reset()
		segs = append(segs, Segment{Text: run, Tokens: cjkTokens(run), IsCJK: true})
	}

	for _, r := range text {
		switch {
		case isCJKRune(r):
			// CJK 会打断英文词：「abc数据def」是三个片段。
			flushWord()
			cjk.WriteRune(r)
		case isWordRune(r):
			flushCJK()
			word.WriteRune(r)
		default:
			// 标点/空白都是分隔符。
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()

	return segs
}

// QueryPart 是查询里的一个语义单元。
//
// Phrase 为 true 时，Text 整体必须作为短语连续出现；
// Phrase 为 false 时，Text 是一个普通检索词。
type QueryPart struct {
	Text   string
	Phrase bool
}

// ParseQuery 解析查询中的引号短语。
//
// 引号内是一个整体（短语检索），引号外按空白分成普通检索词。
// 这是 Hermes session_search 的查询口径：引号用于要求连续出现，
// 不带引号的多个词之间是 OR（任一词命中即可）。
//
// 未配对的引号按普通文本处理，避免把残缺输入误判成短语。
func ParseQuery(query string) []QueryPart {
	var parts []QueryPart
	var current strings.Builder
	inQuote := false

	flush := func(phrase bool) {
		text := strings.TrimSpace(current.String())
		current.Reset()
		if text == "" {
			return
		}
		parts = append(parts, QueryPart{Text: text, Phrase: phrase})
	}

	for _, r := range query {
		switch {
		case r == '"':
			if inQuote {
				flush(true)
				inQuote = false
				continue
			}
			// 引号前已有普通文本时，先把它作为独立检索词。
			if strings.TrimSpace(current.String()) != "" {
				flush(false)
			}
			inQuote = true
		case !inQuote && (r == ' ' || r == '\t' || r == '\n' || r == '\r'):
			flush(false)
		default:
			current.WriteRune(r)
		}
	}
	// 未配对的结尾引号：按普通检索词处理。
	flush(false)
	return parts
}

// QueryGroups 把查询切分成组。
//
// 每个片段一组；组内 token 必须**同时出现**（AND），
// 组与组之间是 OR（「数据库 迁移」命中任一即可）。
func QueryGroups(text string) []Group {
	segs := SegmentText(text)
	if len(segs) == 0 {
		return nil
	}
	groups := make([]Group, 0, len(segs))
	for _, seg := range segs {
		if len(seg.Tokens) == 0 {
			continue
		}
		groups = append(groups, Group{
			Text:   seg.Text,
			Tokens: seg.Tokens,
			IsCJK:  seg.IsCJK,
		})
	}
	if len(groups) == 0 {
		return nil
	}
	return groups
}

// Tokenize 返回全部 token，**保留重复**。
//
// 保留重复是 BM25 的要求：词频 tf 与文档长度 dl 都建立在 token 序列之上
// （同一个词出现三次与出现一次，文档长度不同、词频也不同）。
// 查询侧的去重放在调用方（经典 BM25 不计查询词频）。
func Tokenize(text string) []string {
	segs := SegmentText(text)
	if len(segs) == 0 {
		return nil
	}
	var out []string
	for _, seg := range segs {
		out = append(out, seg.Tokens...)
	}
	return out
}

// TokenizeUnique 返回去重后的 token（保持首次出现的顺序）。
//
// FTS5 的索引文本用它：索引里同一个 token 存一份就够了
// （FTS5 自己会统计词频，而我们的索引文本是「预分词后用空格连接」，
// 重复写入同一个 token 只会虚增文档长度）。
func TokenizeUnique(text string) []string {
	tokens := Tokenize(text)
	if len(tokens) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// MatchWordGroups 判断 text 是否满足查询组序列（普通词口径）。
//
// 规则：每个组自身的 token 必须在文档 token 序列中**连续出现**。
//
// 这与 Hermes cjk_unicode61 的语义一致：cjk_unicode61 把一个 CJK 词展开成
// 连续 bigram，而 FTS5 把同一词发出的连续 token 当作 phrase，于是中文词
// 命中即「子串命中」（2 字起）。
//
// 多个组之间不要求相邻：普通词（不带引号）之间是 OR 关系。
func MatchWordGroups(text string, groups []Group) bool {
	if len(groups) == 0 {
		return false
	}
	docTokens := Tokenize(text)
	if len(docTokens) == 0 {
		return false
	}
	for _, group := range groups {
		if !ContainsTokenSubsequence(docTokens, group.Tokens) {
			return false
		}
	}
	return true
}

// MatchPhraseGroups 判断 text 是否满足引号短语的组序列。
//
// 规则：所有组的 token 拼成一个序列，必须在文档 token 序列中**连续出现**，
// 且顺序一致。组之间也不允许被别的 token 隔开。
//
// 这是引号短语比普通词更严格的地方：普通词只看「词本身连续」，
// 短语还要求「词与词之间也连续」。
func MatchPhraseGroups(text string, groups []Group) bool {
	if len(groups) == 0 {
		return false
	}
	var phraseTokens []string
	for _, group := range groups {
		phraseTokens = append(phraseTokens, group.Tokens...)
	}
	if len(phraseTokens) == 0 {
		return false
	}
	docTokens := Tokenize(text)
	return ContainsTokenSubsequence(docTokens, phraseTokens)
}

// ContainsTokenSubsequence 判断 seq 是否包含 sub 作为连续子序列。
//
// 位置必须连续且顺序一致。短语检索用它做二次位置校验：
// FTS5 的 MATCH 只保证 token 命中，最终是否真的是连续短语仍要校验。
func ContainsTokenSubsequence(seq, sub []string) bool {
	if len(sub) == 0 {
		return true
	}
	if len(sub) > len(seq) {
		return false
	}
	for i := 0; i+len(sub) <= len(seq); i++ {
		match := true
		for j := range sub {
			if seq[i+j] != sub[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// cjkTokens 把一段连续 CJK 切成 token。
//
// 长度 ≥2：重叠 bigram（「数据库」→「数据」「据库」）。
// 长度 =1：unigram（「库」→「库」）——
// 这一条很关键：索引侧从不产生「整段」token，
// 如果查询侧也不产生单字 token，那么单字查询（「库」）永远 0 命中。
func cjkTokens(run string) []string {
	runes := []rune(run)
	if len(runes) == 1 {
		return []string{run}
	}
	out := make([]string, 0, len(runes)-1)
	for i := 0; i+1 < len(runes); i++ {
		out = append(out, string(runes[i:i+2]))
	}
	return out
}

// isCJKRune 判断是不是 CJK 汉字。
//
// 范围与原来的正则 [\x{4e00}-\x{9fff}] 保持一致，
// 避免分词口径在这次改造里发生额外变化。
func isCJKRune(r rune) bool {
	return r >= 0x4e00 && r <= 0x9fff
}

// isWordRune 判断是不是英文/数字词的组成部分。
//
// **下划线不是** —— unicode61 把它当分隔符，
// 这里的口径必须与之一致，否则两条检索路径的结果集会不同。
func isWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}
