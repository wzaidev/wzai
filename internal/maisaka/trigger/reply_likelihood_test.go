package trigger

import (
	"math"
	"testing"
)

// 测试 reply_likelihood 的概率估计。对应 Python 的拟合权重。

func TestEstimateReplyProbability_BotMentioned_HighProbability(t *testing.T) {
	in := LikelihoodInput{
		MentionBot:             true,
		RecentSelfRatio:        0.2,
		RecentMessageCount:     10,
		SecondsSinceBotMessage: 60,
		PendingCount:           3,
	}
	p := EstimateReplyProbability(in)
	if p <= 0.5 {
		t.Fatalf("提到麦麦时概率应较高，实际 %.4f", p)
	}
	if p < 0 || p > 1 {
		t.Fatalf("概率应在 [0,1]，实际 %.4f", p)
	}
}

func TestEstimateReplyProbability_AtOther_LowProbability(t *testing.T) {
	in := LikelihoodInput{
		AtOther:                true,
		RecentSelfRatio:        0.0,
		RecentMessageCount:     5,
		SecondsSinceBotMessage: 30,
		PendingCount:           1,
	}
	p := EstimateReplyProbability(in)
	if p >= 0.5 {
		t.Fatalf("@ 其他人时概率应较低，实际 %.4f", p)
	}
}

func TestEstimateReplyProbability_PendingCountCapped(t *testing.T) {
	base := LikelihoodInput{
		RecentSelfRatio:        0.1,
		RecentMessageCount:     5,
		SecondsSinceBotMessage: 30,
	}
	p1 := EstimateReplyProbability(base) // PendingCount=0
	base.PendingCount = MaxPendingCount
	p2 := EstimateReplyProbability(base)
	if p2 <= p1 {
		t.Fatalf("增加待处理消息数应提高概率，p1=%.4f p2=%.4f", p1, p2)
	}
	base.PendingCount = MaxPendingCount + 100
	p3 := EstimateReplyProbability(base)
	if math.Abs(p3-p2) > 1e-9 {
		t.Fatalf("超过 MaxPendingCount 后应被截断，p2=%.4f p3=%.4f", p2, p3)
	}
}

func TestSummarizePendingTexts(t *testing.T) {
	tests := []struct {
		name            string
		texts           []string
		hasAtBot        bool
		wantAtOther     bool
		wantQuestion    bool
		wantPlaceholder bool
	}{
		{"empty", nil, false, false, false, false},
		{"question", []string{"你在吗？"}, false, false, true, false},
		{"at_other_no_bot", []string{"@张三 你好"}, false, true, false, false},
		{"at_other_with_bot", []string{"@张三 你好"}, true, false, false, false},
		{"placeholder_only", []string{"[表情包"}, false, false, false, true},
		{"mixed_not_placeholder", []string{"[表情包", "你好"}, false, false, false, false},
		{"ascii_question", []string{"really?"}, false, false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			atOther, question, placeholder := SummarizePendingTexts(tt.texts, tt.hasAtBot)
			if atOther != tt.wantAtOther {
				t.Errorf("atOther = %v, want %v", atOther, tt.wantAtOther)
			}
			if question != tt.wantQuestion {
				t.Errorf("question = %v, want %v", question, tt.wantQuestion)
			}
			if placeholder != tt.wantPlaceholder {
				t.Errorf("placeholder = %v, want %v", placeholder, tt.wantPlaceholder)
			}
		})
	}
}
