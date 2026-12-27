package trigger

// 本文件移植 src/maisaka/turn_trigger/reply_likelihood.py。
//
// 估计一批新消息进入 Planner 后会调用 reply 的概率。权重由无必要性门控期间的
// Planner 首轮记录拟合得到；被 @ 的消息由强制触发直接放行，不经过本函数。

import "math"

// MaxPendingCount 是待处理消息数进入函数前的上限，与拟合时的截断一致。
const MaxPendingCount = 20

// DefaultSecondsSinceBotMessage 是上下文中没有麦麦发言时采用的间隔。
const DefaultSecondsSinceBotMessage = 3600.0

// MediaPlaceholderPrefixes 是只有媒体占位、没有文字内容的消息前缀。
var MediaPlaceholderPrefixes = []string{
	"[表情包", "[图片", "[消息类型]", "[CQ:image", "[语音", "[文件]", "[卡片",
}

// 拟合权重：logit = 截距 + Σ 权重 × 特征
const (
	intercept                = -1.2005
	weightMentionBot         = 1.5852
	weightAtOther            = -1.1157
	weightQuestionMark       = 0.4807
	weightPlaceholderOnly    = -1.0281
	weightRecentSelfRatio    = 2.6525
	weightRecentMessageCount = -0.0367
	weightLogSecondsSinceBot = 0.0571
	weightPendingCount       = 0.1012
)

// LikelihoodInput 是估计 reply 概率所需的对话快照，对应 ReplyLikelihoodInput。
type LikelihoodInput struct {
	// MentionBot 新消息中是否提到了麦麦的名字。
	MentionBot bool
	// AtOther 新消息中是否 @ 了麦麦以外的人。
	AtOther bool
	// HasQuestionMark 新消息中是否带问号。
	HasQuestionMark bool
	// PlaceholderOnly 新消息是否全是表情、图片等媒体占位。
	PlaceholderOnly bool
	// RecentSelfRatio 最近 5 分钟的消息里麦麦发言所占比例。
	RecentSelfRatio float64
	// RecentMessageCount 最近 5 分钟的消息条数。
	RecentMessageCount int
	// SecondsSinceBotMessage 距离麦麦上一次发言的秒数。
	SecondsSinceBotMessage float64
	// PendingCount 本批新的外部消息条数。
	PendingCount int
}

// SummarizePendingTexts 从新消息文本得到 (atOther, hasQuestionMark, placeholderOnly)。
//
// 对应 Python 的 summarize_pending_texts。
func SummarizePendingTexts(texts []string, hasAtBot bool) (atOther, hasQuestionMark, placeholderOnly bool) {
	stripped := make([]string, 0, len(texts))
	for _, t := range texts {
		s := trimSpace(t)
		if s == "" {
			continue
		}
		stripped = append(stripped, s)
	}

	if !hasAtBot {
		for _, t := range stripped {
			if contains(t, "@") {
				atOther = true
				break
			}
		}
	}

	for _, t := range stripped {
		if contains(t, "?") || contains(t, "？") {
			hasQuestionMark = true
			break
		}
	}

	if len(stripped) > 0 {
		placeholderOnly = true
		for _, t := range stripped {
			if !hasAnyPrefix(t, MediaPlaceholderPrefixes) {
				placeholderOnly = false
				break
			}
		}
	}
	return
}

// EstimateReplyProbability 估计这批消息进入 Planner 后会调用 reply 的概率。
//
// 对应 Python 的 estimate_reply_probability。
func EstimateReplyProbability(in LikelihoodInput) float64 {
	mentionBot := 0.0
	if in.MentionBot {
		mentionBot = 1.0
	}
	atOther := 0.0
	if in.AtOther {
		atOther = 1.0
	}
	questionMark := 0.0
	if in.HasQuestionMark {
		questionMark = 1.0
	}
	placeholder := 0.0
	if in.PlaceholderOnly {
		placeholder = 1.0
	}

	recentSelfRatio := clampFloat(in.RecentSelfRatio, 0, 1)
	recentMessageCount := maxInt(0, in.RecentMessageCount)
	secondsSinceBot := maxFloat64(0, in.SecondsSinceBotMessage)
	pendingCount := minInt(MaxPendingCount, maxInt(0, in.PendingCount))

	logit := intercept +
		weightMentionBot*mentionBot +
		weightAtOther*atOther +
		weightQuestionMark*questionMark +
		weightPlaceholderOnly*placeholder +
		weightRecentSelfRatio*recentSelfRatio +
		weightRecentMessageCount*float64(recentMessageCount) +
		weightLogSecondsSinceBot*math.Log1p(secondsSinceBot) +
		weightPendingCount*float64(pendingCount)

	return 1.0 / (1.0 + math.Exp(-logit))
}

// ---- 极小工具函数，避免依赖 strings 以保持本文件自包含 ----

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && isSpace(s[start]) {
		start++
	}
	for end > start && isSpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

func contains(s, substr string) bool {
	if len(substr) == 0 {
		return true
	}
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if len(s) >= len(p) && s[:len(p)] == p {
			return true
		}
	}
	return false
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxFloat64(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
