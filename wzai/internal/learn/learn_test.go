package learn

import "testing"

// TestNormalizeExpressionStyle 覆盖表达风格规范化。
func TestNormalizeExpressionStyle(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"使用哈哈", "哈哈"},
		{"哈哈", "哈哈"},
		{"  使用  开心  ", "开心"},
		{"", ""},
	}
	for _, tt := range tests {
		got := NormalizeExpressionStyle(tt.in)
		if got != tt.want {
			t.Errorf("NormalizeExpressionStyle(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TestIsPromptExampleExpressionStyle 覆盖 prompt 示例检测。
func TestIsPromptExampleExpressionStyle(t *testing.T) {
	if !IsPromptExampleExpressionStyle("对对对") {
		t.Error("'对对对' 应识别为 prompt 示例")
	}
	if IsPromptExampleExpressionStyle("自定义风格") {
		t.Error("'自定义风格' 不应识别为 prompt 示例")
	}
}

// TestParseExpressionResponse 覆盖表达响应解析。
func TestParseExpressionResponse(t *testing.T) {
	raw := `[{"situation":"开心","style":"哈哈","id":"1"},{"situation":"难过","style":"呜呜","id":"2"}]`
	expressions, jargons := ParseExpressionResponse(raw)
	if len(expressions) != 2 {
		t.Fatalf("期望 2 个表达，实际 %d", len(expressions))
	}
	if expressions[0].Situation != "开心" || expressions[0].Style != "哈哈" || expressions[0].SourceID != "1" {
		t.Errorf("第一项不符: %+v", expressions[0])
	}
	if len(jargons) != 0 {
		t.Errorf("不应有黑话: %d", len(jargons))
	}
}

// TestParseJargonResponse 覆盖黑话响应解析。
func TestParseJargonResponse(t *testing.T) {
	raw := `[{"content":"yyds","id":"1"},{"content":"xswl","id":"2"}]`
	jargons := ParseJargonResponse(raw)
	if len(jargons) != 2 {
		t.Fatalf("期望 2 个黑话，实际 %d", len(jargons))
	}
	if jargons[0].Content != "yyds" {
		t.Errorf("第一项内容不符: %s", jargons[0].Content)
	}
}

// TestParseExpressionResponseCodeFence 覆盖代码围栏剥离。
func TestParseExpressionResponseCodeFence(t *testing.T) {
	raw := "```json\n[{\"situation\":\"开心\",\"style\":\"哈哈\",\"id\":\"1\"}]\n```"
	expressions, _ := ParseExpressionResponse(raw)
	if len(expressions) != 1 {
		t.Fatalf("代码围栏应被剥离: %d", len(expressions))
	}
}

// TestParseExpressionResponseEmpty 覆盖空响应。
func TestParseExpressionResponseEmpty(t *testing.T) {
	expressions, jargons := ParseExpressionResponse("")
	if expressions != nil || jargons != nil {
		t.Error("空响应应返回 nil")
	}
}

// TestIsSingleCharJargon 覆盖单字黑话判断。
func TestIsSingleCharJargon(t *testing.T) {
	if !IsSingleCharJargon("酷") {
		t.Error("'酷' 应是单字黑话")
	}
	if !IsSingleCharJargon("x") {
		t.Error("'x' 应是单字黑话")
	}
	if IsSingleCharJargon("yyds") {
		t.Error("'yyds' 不是单字")
	}
	if IsSingleCharJargon("") {
		t.Error("空字符串不是单字")
	}
}

// TestPendingBuffer 覆盖待学习缓冲。
func TestPendingBuffer(t *testing.T) {
	b := NewPendingBuffer(5)
	b.Extend(map[string]string{"m1": "text1", "m2": "text2", "m3": "text3"})
	if b.Len() != 3 {
		t.Errorf("数量不符: %d", b.Len())
	}
	snap := b.Snapshot()
	if len(snap) != 3 {
		t.Errorf("快照数量不符: %d", len(snap))
	}
	b.Discard([]string{"m1", "m2"})
	if b.Len() != 1 {
		t.Errorf("消费后数量不符: %d", b.Len())
	}
}

// TestPendingBufferMaxSize 覆盖最大容量淘汰。
func TestPendingBufferMaxSize(t *testing.T) {
	b := NewPendingBuffer(3)
	b.Extend(map[string]string{"m1": "a", "m2": "b", "m3": "c", "m4": "d"})
	if b.Len() != 3 {
		t.Errorf("应淘汰到 3: %d", b.Len())
	}
	if b.DroppedCount() != 1 {
		t.Errorf("淘汰计数不符: %d", b.DroppedCount())
	}
}

// TestWeightedSample 覆盖加权采样。
func TestWeightedSample(t *testing.T) {
	population := []map[string]any{
		{"id": "1", "count": 10},
		{"id": "2", "count": 5},
		{"id": "3", "count": 1},
	}
	sample := WeightedSample(population, 2)
	if len(sample) != 2 {
		t.Fatalf("期望采样 2 个: %d", len(sample))
	}
}

// TestWeightedSampleAll 覆盖 k >= len 时返回全部。
func TestWeightedSampleAll(t *testing.T) {
	population := []map[string]any{
		{"id": "1", "count": 1},
		{"id": "2", "count": 2},
	}
	sample := WeightedSample(population, 5)
	if len(sample) != 2 {
		t.Fatalf("k >= len 时应返回全部: %d", len(sample))
	}
}

// TestWeightedSampleEmpty 覆盖空输入。
func TestWeightedSampleEmpty(t *testing.T) {
	if WeightedSample(nil, 5) != nil {
		t.Error("空输入应返回 nil")
	}
	if WeightedSample([]map[string]any{{"id": "1"}}, 0) != nil {
		t.Error("k=0 应返回 nil")
	}
}

// TestContainsCJK 覆盖 CJK 判断。
func TestContainsCJK(t *testing.T) {
	if !ContainsCJK("中文") {
		t.Error("应包含 CJK")
	}
	if ContainsCJK("english") {
		t.Error("英文不应包含 CJK")
	}
}

// TestExtractLearningText 覆盖学习文本提取。
func TestExtractLearningText(t *testing.T) {
	got := ExtractLearningText([]string{"hello", "world"})
	if got != "hello world" {
		t.Errorf("提取结果不符: %s", got)
	}
	got = ExtractLearningText([]string{"  ", "", "text"})
	if got != "text" {
		t.Errorf("应跳过空文本: %s", got)
	}
}
