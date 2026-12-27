package personfact

import (
	"testing"
)

// TestVerifyDirectPersonFact 覆盖人物事实核验。
func TestVerifyDirectPersonFact(t *testing.T) {
	tests := []struct {
		name          string
		fact          string
		evidenceQuote string
		personName    string
		want          bool
	}{
		{
			name:          "第一人称匹配第三人称事实",
			fact:          "他喜欢打游戏",
			evidenceQuote: "我喜欢打游戏",
			personName:    "小明",
			want:          true,
		},
		{
			name:          "临时性标记拒绝",
			fact:          "他今天去北京",
			evidenceQuote: "我今天去北京",
			personName:    "小明",
			want:          false,
		},
		{
			name:          "其他主语拒绝",
			fact:          "他喜欢游戏",
			evidenceQuote: "我们喜欢游戏",
			personName:    "小明",
			want:          false,
		},
		{
			name:          "谓语不匹配",
			fact:          "他喜欢打球",
			evidenceQuote: "我喜欢打游戏",
			personName:    "小明",
			want:          false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := VerifyDirectPersonFact(tt.fact, "msg1", tt.evidenceQuote, "pid1", tt.personName, "sid1")
			if got != tt.want {
				t.Errorf("VerifyDirectPersonFact() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestVerifyDirectPersonFactMissingFields 覆盖缺失字段。
func TestVerifyDirectPersonFactMissingFields(t *testing.T) {
	if VerifyDirectPersonFact("", "mid", "quote", "pid", "name", "sid") {
		t.Error("空 fact 应返回 false")
	}
	if VerifyDirectPersonFact("fact", "", "quote", "pid", "name", "sid") {
		t.Error("空 evidenceMessageID 应返回 false")
	}
}

// TestParseFactItems 覆盖事实项解析。
func TestParseFactItems(t *testing.T) {
	raw := `[{"fact":"他喜欢打游戏","evidence_message_id":"m1","evidence_quote":"我喜欢打游戏"}]`
	items := ParseFactItems(raw)
	if len(items) != 1 {
		t.Fatalf("期望 1 项，实际 %d", len(items))
	}
	if items[0].Fact != "他喜欢打游戏" {
		t.Errorf("事实内容不符: %s", items[0].Fact)
	}
}

// TestParseFactItemsEmpty 覆盖空数组。
func TestParseFactItemsEmpty(t *testing.T) {
	if items := ParseFactItems("[]"); len(items) != 0 {
		t.Errorf("空数组应返回空: %d", len(items))
	}
	if items := ParseFactItems(""); len(items) != 0 {
		t.Errorf("空字符串应返回 nil: %d", len(items))
	}
}

// TestParseFactItemsCodeFence 覆盖代码围栏剥离。
func TestParseFactItemsCodeFence(t *testing.T) {
	raw := "```json\n[{\"fact\":\"他喜欢游戏\",\"evidence_message_id\":\"m1\",\"evidence_quote\":\"我喜欢游戏\"}]\n```"
	items := ParseFactItems(raw)
	if len(items) != 1 {
		t.Fatalf("代码围栏应被剥离，期望 1 项: %d", len(items))
	}
}

// TestParseFactItemsDedup 覆盖去重。
func TestParseFactItemsDedup(t *testing.T) {
	raw := `[{"fact":"他喜欢游戏","evidence_message_id":"m1","evidence_quote":"我喜欢游戏"},{"fact":"他喜欢游戏","evidence_message_id":"m2","evidence_quote":"我喜欢游戏"}]`
	items := ParseFactItems(raw)
	if len(items) != 1 {
		t.Errorf("重复事实应去重: %d", len(items))
	}
}

// TestParseFactItemsMinLength 覆盖最小长度过滤。
func TestParseFactItemsMinLength(t *testing.T) {
	raw := `[{"fact":"短","evidence_message_id":"m1","evidence_quote":"短"}]`
	items := ParseFactItems(raw)
	if len(items) != 0 {
		t.Errorf("过短事实应被过滤: %d", len(items))
	}
}

// TestLooksEphemeral 覆盖临时性判断。
func TestLooksEphemeral(t *testing.T) {
	if !LooksEphemeral("哈哈") {
		t.Error("'哈哈' 应判断为临时性")
	}
	if !LooksEphemeral("好的") {
		t.Error("'好的' 应判断为临时性")
	}
	if !LooksEphemeral("") {
		t.Error("空文本应判断为临时性")
	}
	if LooksEphemeral("我今天学习了Go语言编程") {
		t.Error("长文本不应判断为临时性")
	}
}
