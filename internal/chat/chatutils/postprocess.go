package chatutils

import (
	"context"
	"regexp"
	"strings"

	"github.com/maibot/maibot/internal/config"
)

// bracketChinesePattern 匹配被 ()/[]/（） 包裹且包含中文的内容。
//
// Python 使用带 lookahead 的 `[(\[（](?=.*[一-鿿]).*?[)\]）]`；
// Go RE2 不支持 lookahead，这里用等价的「括号内出现中文」模式，
// 对常见回复文本行为一致（不跨嵌套括号）。
var bracketChinesePattern = regexp.MustCompile(`[(\[（][^)\]）]*[一-鿿][^)\]）]*[)\]）]`)

// PostProcessOptions 是回复后处理参数。
//
// 字段与 Python global_config.response_post_process / response_splitter /
// chinese_typo 一一对应。
type PostProcessOptions struct {
	EnableResponsePostProcess bool
	EnableSplitter            bool
	EnableChineseTypo         bool
	EnableKaomojiProtection   bool
	MaxLength                 int
	MaxSentenceNum            int
	MaxSplitNum               int
	EnableOverflowReturnAll   bool

	// 错别字纠正段设置。
	EnableCorrectionQuote      bool
	CorrectionQuoteProbability float64

	BotNickname   string
	Rand          Float64Source
	TypoGenerator *ChineseTypoGenerator
}

// PostProcessOptionsFromConfig 从主配置构造后处理参数。
func PostProcessOptionsFromConfig(cfg *config.Config) PostProcessOptions {
	if cfg == nil {
		return PostProcessOptions{}
	}
	return PostProcessOptions{
		EnableResponsePostProcess:  cfg.ResponsePostProcess.EnableResponsePostProcess,
		EnableSplitter:             cfg.ResponseSplitter.Enable,
		EnableChineseTypo:          cfg.ChineseTypo.Enable,
		EnableKaomojiProtection:    cfg.ResponseSplitter.EnableKaomojiProtection,
		MaxLength:                  cfg.ResponseSplitter.MaxLength,
		MaxSentenceNum:             cfg.ResponseSplitter.MaxSentenceNum,
		MaxSplitNum:                cfg.ResponseSplitter.MaxSplitNum,
		EnableOverflowReturnAll:    cfg.ResponseSplitter.EnableOverflowReturnAll,
		EnableCorrectionQuote:      cfg.ChineseTypo.EnableCorrectionQuote,
		CorrectionQuoteProbability: cfg.ChineseTypo.CorrectionQuoteProbability,
		BotNickname:                cfg.Bot.Nickname,
	}
}

// RandomDefaultReply 获取随机默认回复。
//
// 对应 Python：utils._get_random_default_reply。
func RandomDefaultReply(nickname string, randFloat Float64Source) string {
	replies := []string{
		nickname + "不知道哦",
		nickname + "不知道",
		"不知道哦",
		"不知道",
		"不晓得",
		"懒得说",
		"()",
	}
	idx := int(randomFloat(randFloat) * float64(len(replies)))
	if idx < 0 || idx >= len(replies) {
		idx = 0
	}
	return replies[idx]
}

// ApplyResponsePostProcessing 对已完成断句的文本执行错别字注入和纠正段处理。
//
// 对应 Python：utils._apply_response_post_processing。
func ApplyResponsePostProcessing(splitSentences []SentenceSegment, opts PostProcessOptions) []ProcessedResponseSegment {
	segments := make([]ProcessedResponseSegment, 0, len(splitSentences))
	for _, sentence := range splitSentences {
		if opts.TypoGenerator == nil {
			segments = append(segments, ProcessedResponseSegment{Text: sentence.Content, Separator: sentence.Separator})
			continue
		}
		typoedText, correction := opts.TypoGenerator.CreateTypoSentence(sentence.Content)
		if correction == "" {
			segments = append(segments, ProcessedResponseSegment{Text: typoedText, Separator: sentence.Separator})
			continue
		}
		if randomFloat(opts.Rand) < 0.5 {
			quotePrevious := opts.EnableCorrectionQuote &&
				randomFloat(opts.Rand) < opts.CorrectionQuoteProbability
			segments = append(segments,
				ProcessedResponseSegment{Text: typoedText, Separator: sentence.Separator},
				ProcessedResponseSegment{Text: correction, QuotePrevious: quotePrevious, IsCorrection: true},
			)
			continue
		}
		segments = append(segments, ProcessedResponseSegment{Text: sentence.Content, Separator: sentence.Separator})
	}
	return segments
}

// ProcessLLMResponseSegments 处理回复文本，并保留错别字纠正消息的引用提示。
//
// 对应 Python：utils.process_llm_response_segments。
func ProcessLLMResponseSegments(text string, opts PostProcessOptions) []ProcessedResponseSegment {
	if !opts.EnableResponsePostProcess {
		return []ProcessedResponseSegment{{Text: text}}
	}

	protectedText := text
	kaomojiMapping := map[string]string{}
	if opts.EnableKaomojiProtection {
		protectedText, kaomojiMapping = ProtectKaomoji(text)
	}

	cleanedText := bracketChinesePattern.ReplaceAllString(protectedText, "")
	if cleanedText == "" {
		return []ProcessedResponseSegment{{Text: "呃呃"}}
	}

	maxLength := opts.MaxLength * 2
	if GetWesternRatio(cleanedText) < 0.1 && len([]rune(cleanedText)) > maxLength {
		return []ProcessedResponseSegment{{Text: RandomDefaultReply(opts.BotNickname, opts.Rand)}}
	}

	var splitSentences []SentenceSegment
	if opts.EnableSplitter {
		splitSentences = SplitIntoSentenceSegments(cleanedText, opts.Rand)
	} else {
		splitSentences = []SentenceSegment{{Content: cleanedText}}
	}

	segments := ApplyResponsePostProcessing(splitSentences, opts)

	if len(segments) > opts.MaxSentenceNum {
		if opts.EnableOverflowReturnAll {
			segments = []ProcessedResponseSegment{{Text: cleanedText}}
		} else {
			return []ProcessedResponseSegment{{Text: RandomDefaultReply(opts.BotNickname, opts.Rand)}}
		}
	}

	segments = MergeProcessedSegmentsToMaxCount(segments, opts.MaxSplitNum)

	if opts.EnableKaomojiProtection && len(kaomojiMapping) > 0 {
		texts := make([]string, 0, len(segments))
		for _, segment := range segments {
			texts = append(texts, segment.Text)
		}
		recovered := RecoverKaomoji(texts, kaomojiMapping)
		for i := range segments {
			segments[i].Text = recovered[i]
		}
	}
	return segments
}

// ProcessLLMResponse 处理回复文本，并返回兼容旧调用链的纯文本列表。
//
// 对应 Python：utils.process_llm_response。
func ProcessLLMResponse(text string, opts PostProcessOptions) []string {
	segments := ProcessLLMResponseSegments(text, opts)
	out := make([]string, 0, len(segments))
	for _, segment := range segments {
		out = append(out, segment.Text)
	}
	return out
}

// ProcessLLMResponseSegmentsAsync 支持使用 LLM 按语义断句。
//
// 对应 Python：utils.process_llm_response_segments_async。
// complete 为 nil 或配置模式不是 "llm" 时退回规则断句。
func ProcessLLMResponseSegmentsAsync(
	ctx context.Context,
	complete TextCompletionFunc,
	text string,
	opts PostProcessOptions,
	mode string,
) ([]ProcessedResponseSegment, error) {
	if mode != "llm" || complete == nil || !opts.EnableResponsePostProcess || !opts.EnableSplitter {
		return ProcessLLMResponseSegments(text, opts), nil
	}

	splitSentences, err := SplitTextWithLLM(ctx, complete, text)
	if err != nil {
		// LLM 断句失败时本次回复不断句，与 Python 行为一致。
		splitSentences = []SentenceSegment{{Content: text}}
	}
	segments := ApplyResponsePostProcessing(splitSentences, opts)
	if len(segments) > opts.MaxSentenceNum {
		if opts.EnableOverflowReturnAll {
			return []ProcessedResponseSegment{{Text: text}}, nil
		}
		return []ProcessedResponseSegment{{Text: RandomDefaultReply(opts.BotNickname, opts.Rand)}}, nil
	}
	return MergeProcessedSegmentsToMaxCount(segments, opts.MaxSplitNum), nil
}

// SplitSentencesByRule 是规则断句的便捷入口（供测试与其他包复用）。
func SplitSentencesByRule(text string) []string {
	segments := SplitIntoSentenceSegments(strings.TrimSpace(text), nil)
	out := make([]string, 0, len(segments))
	for _, seg := range segments {
		out = append(out, seg.Content)
	}
	return out
}
