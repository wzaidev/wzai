package emoji

import "testing"

// TestNormalizeTagText 覆盖标签规范化。
func TestNormalizeTagText(t *testing.T) {
	tests := []struct {
		input string
		want  []string
	}{
		{"开心,快乐", []string{"开心", "快乐"}},
		{"开心，快乐、兴奋", []string{"开心", "快乐", "兴奋"}},
		{"", nil},
		{"  ", nil},
		{"开心\n快乐", []string{"开心", "快乐"}},
	}
	for _, tt := range tests {
		got := NormalizeTagText(tt.input)
		if len(got) != len(tt.want) {
			t.Errorf("NormalizeTagText(%q) = %v, want %v", tt.input, got, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("NormalizeTagText(%q)[%d] = %q, want %q", tt.input, i, got[i], tt.want[i])
			}
		}
	}
}

// TestNormalizeTagTextDedup 覆盖去重。
func TestNormalizeTagTextDedup(t *testing.T) {
	got := NormalizeTagText("开心,开心,Happy,happy")
	// "happy" 大小写不同应去重。
	if len(got) != 2 {
		t.Errorf("去重后应剩 2 个: %v", got)
	}
}

// TestEmojiSelectionScore 覆盖表情选择评分。
func TestEmojiSelectionScore(t *testing.T) {
	// 完全匹配应得 1.0。
	score := EmojiSelectionScore("开心", "开心,快乐")
	if score != 1.0 {
		t.Errorf("完全匹配应得 1.0: %v", score)
	}
	// 部分匹配。
	score = EmojiSelectionScore("开心", "快乐,兴奋")
	if score >= 1.0 {
		t.Errorf("不匹配应低于 1.0: %v", score)
	}
	// 空描述。
	score = EmojiSelectionScore("开心", "")
	if score != 0 {
		t.Errorf("空描述应得 0: %v", score)
	}
	// 空请求。
	score = EmojiSelectionScore("", "开心")
	if score != 0 {
		t.Errorf("空请求应得 0: %v", score)
	}
}

// TestEmotionSimilarity 覆盖情绪相似度。
func TestEmotionSimilarity(t *testing.T) {
	if emotionSimilarity("abc", "abc") != 1.0 {
		t.Error("相同字符串应得 1.0")
	}
	if emotionSimilarity("", "abc") != 0 {
		t.Error("空字符串应得 0")
	}
	// "kitten" vs "sitting" 编辑距离 3，相似度 = 1 - 3/7。
	score := emotionSimilarity("kitten", "sitting")
	expected := 1.0 - 3.0/7.0
	if score != expected {
		t.Errorf("kitten/sitting 相似度不符: %v != %v", score, expected)
	}
}

// TestHashBytes 覆盖哈希计算。
func TestHashBytes(t *testing.T) {
	h1 := HashBytes([]byte("test"))
	h2 := HashBytes([]byte("test"))
	if h1 != h2 {
		t.Error("相同输入应生成相同哈希")
	}
	h3 := HashBytes([]byte("other"))
	if h1 == h3 {
		t.Error("不同输入应有不同哈希")
	}
	if len(h1) != 64 {
		t.Errorf("SHA256 哈希应为 64 字符: %d", len(h1))
	}
}
