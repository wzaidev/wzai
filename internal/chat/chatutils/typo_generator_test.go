package chatutils

import "testing"

func TestTypoGenerator_BasicReplacement(t *testing.T) {
	// 使用内置数据；固定随机源使替换概率为 1。
	randAlways := func() float64 { return 0 }
	gen := NewChineseTypoGenerator(TypoConfig{
		ErrorRate:       1.0,
		MinFreq:         0,
		ToneErrorRate:   0,
		WordReplaceRate: 0,
		MaxFreqDiff:     200,
	}, nil, randAlways)

	original := "你好"
	result, correction := gen.CreateTypoSentence(original)
	if result == "" {
		t.Fatal("错字版不应为空")
	}
	// 固定随机源总返回 0，不应返回纠正建议（0.5 阈值，0 < 0.5 触发纠正建议逻辑）。
	// 这里只验证不 panic 且返回非空。
	_ = correction
}

func TestTypoGenerator_NoPanicOnEmpty(t *testing.T) {
	gen := NewChineseTypoGenerator(DefaultTypoConfig(), nil, nil)
	result, _ := gen.CreateTypoSentence("")
	if result != "" {
		t.Fatalf("空输入应返回空字符串，实际 %q", result)
	}
}

func TestTypoGenerator_NonChinesePassthrough(t *testing.T) {
	gen := NewChineseTypoGenerator(TypoConfig{
		ErrorRate:       1.0,
		MinFreq:         0,
		ToneErrorRate:   1.0,
		WordReplaceRate: 1.0,
		MaxFreqDiff:     200,
	}, nil, nil)
	result, _ := gen.CreateTypoSentence("hello world")
	if result != "hello world" {
		t.Fatalf("非中文应原样返回，实际 %q", result)
	}
}

func TestTypoGenerator_SetParams(t *testing.T) {
	gen := NewChineseTypoGenerator(DefaultTypoConfig(), nil, nil)
	gen.SetParams(TypoConfig{ErrorRate: 0.5})
	if gen.cfg.ErrorRate != 0.5 {
		t.Fatalf("SetParams 应更新配置，实际 %v", gen.cfg.ErrorRate)
	}
}

func TestFormatTypoInfo_Empty(t *testing.T) {
	if FormatTypoInfo(nil) != "未生成错别字" {
		t.Fatal("空明细应返回未生成错别字")
	}
}

func TestDefaultTypoData_HasPinyin(t *testing.T) {
	data := DefaultTypoData()
	if len(data.PinyinDict) == 0 {
		t.Fatal("内置拼音表不应为空")
	}
	if _, ok := data.PinyinDict["shi"]; !ok {
		t.Fatal("内置拼音表应包含 shi")
	}
}

func TestIsChineseChar(t *testing.T) {
	if !IsChineseChar('你') {
		t.Fatal("你 应是汉字")
	}
	if IsChineseChar('a') {
		t.Fatal("a 不应是汉字")
	}
}
