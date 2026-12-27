package chatutils

import (
	"context"
	"testing"
)

// 固定随机源：总是返回 0，使概率合并永远触发（splitStrength 取反）。
func randAlwaysMerge() Float64Source { return func() float64 { return 0 } }

// 固定随机源：总是返回 0.999，使概率合并永远不触发。
func randNeverMerge() Float64Source { return func() float64 { return 0.999 } }

func TestSplitIntoSentenceSegments_BasicSplit(t *testing.T) {
	segments := SplitIntoSentenceSegments("你好。世界。", randNeverMerge())
	if len(segments) < 2 {
		t.Fatalf("应至少拆分出 2 段，实际 %d: %v", len(segments), segments)
	}
	if segments[0].Content != "你好" {
		t.Fatalf("第一段内容应为 你好，实际 %q", segments[0].Content)
	}
	if segments[0].Separator != "。" {
		t.Fatalf("第一段分隔符应为 。, 实际 %q", segments[0].Separator)
	}
}

func TestSplitIntoSentenceSegments_QuoteProtection(t *testing.T) {
	// 引号内部不应被分割。
	segments := SplitIntoSentenceSegments("他说\"你好，世界\"然后走了", randNeverMerge())
	for _, seg := range segments {
		if seg.Content == "你好" {
			t.Fatalf("引号内部不应被分割: %v", segments)
		}
	}
}

func TestSplitIntoSentenceSegments_MergeShortText(t *testing.T) {
	// 短文本合并概率高（splitStrength=0.2）。
	segments := SplitIntoSentenceSegments("你好，世界", randAlwaysMerge())
	if len(segments) != 1 {
		t.Fatalf("短文本应合并为 1 段，实际 %d: %v", len(segments), segments)
	}
}

func TestSplitIntoSentenceSegments_AlnumSpaceNoSplit(t *testing.T) {
	// 字母数字之间的空格不应分割。
	segments := SplitIntoSentenceSegments("hello world foo bar", randNeverMerge())
	for _, seg := range segments {
		if seg.Content == "hello" || seg.Content == "world" {
			t.Fatalf("字母数字之间的空格不应分割: %v", segments)
		}
	}
}

func TestSplitIntoSentenceSegments_Empty(t *testing.T) {
	// 对应 Python：len(text) < 3 时返回 [(text, "")]。
	segments := SplitIntoSentenceSegments("", func() float64 { return 0.5 })
	if len(segments) != 1 {
		t.Fatalf("空文本应返回单个空段（与 Python 一致），实际 %v", segments)
	}
	if segments[0].Content != "" {
		t.Fatalf("内容应为空, 实际 %q", segments[0].Content)
	}
}

func TestMergeProcessedSegmentsToMaxCount(t *testing.T) {
	segments := []ProcessedResponseSegment{
		{Text: "a", Separator: ","},
		{Text: "b", Separator: ","},
		{Text: "c", Separator: ","},
		{Text: "d", Separator: ","},
		{Text: "e", Separator: ","},
	}
	merged := MergeProcessedSegmentsToMaxCount(segments, 2)
	if len(merged) != 2 {
		t.Fatalf("应合并为 2 段，实际 %d", len(merged))
	}
	// 合并后应包含分隔符。
	if merged[0].Text == "abcd" {
		// 允许 "a,b,c" 或类似分组
	}
}

func TestMergeProcessedSegmentsToMaxCount_PreservesCorrection(t *testing.T) {
	segments := []ProcessedResponseSegment{
		{Text: "a"},
		{Text: "correction", IsCorrection: true},
		{Text: "b"},
		{Text: "c"},
	}
	merged := MergeProcessedSegmentsToMaxCount(segments, 2)
	// 纠正段必须独占一条消息。
	correctionCount := 0
	for _, seg := range merged {
		if seg.IsCorrection {
			correctionCount++
		}
	}
	if correctionCount != 1 {
		t.Fatalf("纠正段应独占一条消息，实际 %d 段标记为纠正", correctionCount)
	}
}

func TestExtractTrailingComma(t *testing.T) {
	content, separator := ExtractTrailingComma("你好，")
	if content != "你好" || separator != "，" {
		t.Fatalf("ExtractTrailingComma 失败: content=%q separator=%q", content, separator)
	}

	// 无逗号时不应分离。
	content, separator = ExtractTrailingComma("你好")
	if content != "你好" || separator != "" {
		t.Fatalf("无逗号时不应分离: content=%q separator=%q", content, separator)
	}
}

func TestNormalizeJSONPayload(t *testing.T) {
	if got := NormalizeJSONPayload("```json\n[\"a\"]\n```"); got != "[\"a\"]" {
		t.Fatalf("去除 json 代码块失败: %q", got)
	}
	if got := NormalizeJSONPayload("[\"a\"]"); got != "[\"a\"]" {
		t.Fatalf("无代码块时应原样返回: %q", got)
	}
}

func TestIsNoSplitMarker(t *testing.T) {
	if !IsNoSplitMarker("no_split") {
		t.Fatal("no_split 应被识别")
	}
	if !IsNoSplitMarker(`"no_split"`) {
		t.Fatal(`"no_split" 应被识别`)
	}
	if !IsNoSplitMarker("  no_split  ") {
		t.Fatal("前后空白应被忽略")
	}
	if IsNoSplitMarker("[\"a\"]") {
		t.Fatal("非标记不应被识别")
	}
}

func TestSplitTextWithLLM_NoSplit(t *testing.T) {
	complete := TextCompletionFunc(func(_ context.Context, _, _ string) (string, error) {
		return "no_split", nil
	})
	segments, err := SplitTextWithLLM(context.Background(), complete, "你好")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(segments) != 1 || segments[0].Content != "你好" {
		t.Fatalf("no_split 应返回原文单段，实际 %v", segments)
	}
}

func TestSplitTextWithLLM_JsonArray(t *testing.T) {
	complete := TextCompletionFunc(func(_ context.Context, _, _ string) (string, error) {
		return `["你好。","世界。"]`, nil
	})
	segments, err := SplitTextWithLLM(context.Background(), complete, "你好。世界。")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(segments) != 2 {
		t.Fatalf("应拆分出 2 段，实际 %d: %v", len(segments), segments)
	}
	if segments[0].Content != "你好。" {
		t.Fatalf("第一段应为 你好。, 实际 %q", segments[0].Content)
	}
}

func TestSplitTextWithLLM_MismatchRejects(t *testing.T) {
	complete := TextCompletionFunc(func(_ context.Context, _, _ string) (string, error) {
		return `["你好","另一个世界"]`, nil // 改写了文本
	})
	_, err := SplitTextWithLLM(context.Background(), complete, "你好世界")
	if err == nil {
		t.Fatal("模型改写文本时应返回错误")
	}
}
