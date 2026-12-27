package wordfreq

import (
	"testing"
)

// TestTokenizeCJKBigram 覆盖 CJK bigram 切分。
func TestTokenizeCJKBigram(t *testing.T) {
	tokens := Tokenize("我购买了很多商品")
	t.Logf("tokens: %v", tokens)
	// 应该包含 bigram。
	if len(tokens) == 0 {
		t.Fatal("CJK 文本应切分出 token")
	}
	// "商品" 应该出现（非停用词）。
	found := false
	for _, tok := range tokens {
		if tok == "商品" {
			found = true
		}
	}
	if !found {
		t.Errorf("未找到 bigram '商品'，tokens: %v", tokens)
	}
}

// TestTokenizeLatinWord 覆盖拉丁单词切分。
func TestTokenizeLatinWord(t *testing.T) {
	tokens := Tokenize("hello world Golang")
	found := map[string]bool{}
	for _, tok := range tokens {
		found[tok] = true
	}
	if !found["hello"] {
		t.Errorf("未找到 'hello'，tokens: %v", tokens)
	}
	if !found["world"] {
		t.Errorf("未找到 'world'，tokens: %v", tokens)
	}
	if !found["golang"] {
		t.Errorf("未找到 'golang'（应小写），tokens: %v", tokens)
	}
}

// TestTokenizeStopWordFiltered 覆盖停用词过滤。
func TestTokenizeStopWordFiltered(t *testing.T) {
	tokens := Tokenize("我的一些今天")
	// "我的""一些""今天" 都是停用词，但 bigram "我的" 等可能仍被过滤。
	for _, tok := range tokens {
		if tok == "今天" || tok == "一些" {
			t.Errorf("停用词未被过滤: %s", tok)
		}
	}
}

// TestTokenizeNoiseRemoved 覆盖 URL/CQ 码/@ 移除。
func TestTokenizeNoiseRemoved(t *testing.T) {
	tokens := Tokenize("看这个 https://example.com/page [CQ:at,qq=123] @某人 你好世界")
	// URL/CQ/@ 不应出现在 token 中。
	for _, tok := range tokens {
		if tok == "https://example.com/page" || tok == "[CQ:at,qq=123]" || tok == "@某人" {
			t.Errorf("噪声未被移除: %s", tok)
		}
	}
}

// TestTokenizeEmpty 覆盖空文本。
func TestTokenizeEmpty(t *testing.T) {
	if len(Tokenize("")) != 0 {
		t.Error("空文本应返回空切片")
	}
	if len(Tokenize("   ")) != 0 {
		t.Error("纯空白应返回空切片")
	}
}

// TestBuildFrequencyBasic 覆盖基本词频统计。
func TestBuildFrequencyBasic(t *testing.T) {
	texts := []string{
		"购买商品很快乐",
		"商品快乐购买",
		"快乐商品购买",
	}
	items := BuildFrequency(texts, 50, 2)
	if len(items) == 0 {
		t.Fatal("应返回词频项")
	}
	// "商品" 应出现且 count >= 3。
	for _, item := range items {
		if item.Term == "商品" && item.Count >= 3 {
			return
		}
	}
	t.Errorf("未找到高频短语 '商品': %v", items)
}

// TestBuildFrequencyMinCount 覆盖 minCount 过滤。
func TestBuildFrequencyMinCount(t *testing.T) {
	texts := []string{
		"独特词语",
		"另一个文本",
	}
	items := BuildFrequency(texts, 50, 2)
	// 所有词都只出现一次，应被 minCount=2 过滤。
	for _, item := range items {
		if item.Count < 2 {
			t.Errorf("minCount 过滤失败: %s count=%d", item.Term, item.Count)
		}
	}
}

// TestBuildFrequencyLimit 覆盖 limit 截断。
func TestBuildFrequencyLimit(t *testing.T) {
	texts := []string{
		"苹果 香蕉 橘子 葡萄 西瓜",
		"苹果 香蕉 橘子 葡萄 西瓜",
		"苹果 香蕉 橘子 葡萄 西瓜",
	}
	items := BuildFrequency(texts, 2, 1)
	if len(items) > 2 {
		t.Errorf("limit 截断失败，返回 %d 项", len(items))
	}
}

// TestBuildFrequencyMessageCount 覆盖消息覆盖数。
func TestBuildFrequencyMessageCount(t *testing.T) {
	texts := []string{
		"商品 商品",
		"商品",
	}
	items := BuildFrequency(texts, 50, 1)
	for _, item := range items {
		if item.Term == "商品" {
			// "商品" 在第一条消息出现两次，第二条出现一次，
			// 但 message_count 只计消息数，应为 2。
			if item.MessageCount != 2 {
				t.Errorf("消息覆盖数不符: %d", item.MessageCount)
			}
			return
		}
	}
	t.Error("未找到 '商品'")
}
