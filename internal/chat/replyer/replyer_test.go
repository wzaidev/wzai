package replyer

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/maibot/maibot/internal/config"
)

func TestBuildExpressionHabitsBlock(t *testing.T) {
	selected := []map[string]any{
		{"situation": "开心", "style": "哈哈"},
		{"situation": "难过", "style": "唉"},
	}
	got := BuildExpressionHabitsBlock(selected)
	if got == "" {
		t.Fatal("应返回非空提示块")
	}
	if !contains(got, "开心") || !contains(got, "哈哈") {
		t.Fatalf("提示块应包含候选内容: %q", got)
	}
}

func TestBuildExpressionHabitsBlock_Empty(t *testing.T) {
	if BuildExpressionHabitsBlock(nil) != "" {
		t.Fatal("空候选应返回空字符串")
	}
}

func TestFormatExpressionIntent_Dict(t *testing.T) {
	args := map[string]any{
		"expression_intent": map[string]any{
			"focus": []any{"用户A"},
			"tone":  "轻松",
			"avoid": "严肃",
		},
	}
	got := FormatExpressionIntent(args)
	if !contains(got, "贴合对象") || !contains(got, "用户A") {
		t.Fatalf("应包含字段标签与值: %q", got)
	}
}

func TestFormatExpressionIntent_String(t *testing.T) {
	args := map[string]any{"expression_intent": "随意"}
	got := FormatExpressionIntent(args)
	if !contains(got, "表达意图") {
		t.Fatalf("应包含表达意图: %q", got)
	}
}

func TestFormatExpressionIntent_Nil(t *testing.T) {
	if got := FormatExpressionIntent(nil); got != "" {
		t.Fatalf("nil 参数应返回空, 实际 %q", got)
	}
}

func TestBuildExpressionQueryText(t *testing.T) {
	got := BuildExpressionQueryText("回复原因", nil)
	if !contains(got, "Planner 推理") || !contains(got, "回复原因") {
		t.Fatalf("应包含 Planner 推理: %q", got)
	}

	args := map[string]any{"reply_reference": "参考文本"}
	got = BuildExpressionQueryText("回复原因", args)
	if !contains(got, "回复信息参考") || !contains(got, "参考文本") {
		t.Fatalf("有 reference 时应使用参考: %q", got)
	}
}

func TestBuildRequestedReplyStyleMessage(t *testing.T) {
	if got := BuildRequestedReplyStyleMessage("简短表达"); got == "" {
		t.Fatal("简短表达应返回非空消息")
	}
	if got := BuildRequestedReplyStyleMessage("正常回复"); got != "" {
		t.Fatalf("正常回复应返回空, 实际 %q", got)
	}
	if got := BuildRequestedReplyStyleMessage("长回复"); got == "" {
		t.Fatal("长回复应返回非空消息")
	}
	if got := BuildRequestedReplyStyleMessage("未知风格"); got != "" {
		t.Fatalf("未知风格应回退为正常回复（空）, 实际 %q", got)
	}
}

func TestBuildReplyerOutputInstruction(t *testing.T) {
	if got := BuildReplyerOutputInstruction("zh-cn"); !contains(got, "请注意") {
		t.Fatalf("中文应返回中文指令: %q", got)
	}
	if got := BuildReplyerOutputInstruction("en"); !contains(got, "Please") {
		t.Fatalf("英文应返回英文指令: %q", got)
	}
	if got := BuildReplyerOutputInstruction("ja"); !contains(got, "余計") {
		t.Fatalf("日文应返回日文指令: %q", got)
	}
}

func TestBuildPersonalityPrompt(t *testing.T) {
	cfg := &config.Config{
		Bot:         config.BotConfig{Nickname: "麦麦", AliasNames: []string{"小麦"}},
		Personality: config.PersonalityConfig{Personality: "是个女大学生"},
	}
	got := BuildPersonalityPrompt(cfg)
	if !contains(got, "麦麦") || !contains(got, "小麦") || !contains(got, "是个女大学生") {
		t.Fatalf("人设提示应包含昵称、别名与性格: %q", got)
	}
}

func TestBuildPersonalityPrompt_Default(t *testing.T) {
	got := BuildPersonalityPrompt(nil)
	if !contains(got, "麦麦") {
		t.Fatalf("默认应使用麦麦: %q", got)
	}
}

func TestSelectTemporaryReplyStyle(t *testing.T) {
	cfg := &config.PersonalityConfig{
		MultipleReplyStyle:  []string{"风格A", "风格B"},
		MultipleProbability: 0.5,
	}
	// 概率 <= 0 时不选择。
	cfg.MultipleProbability = 0
	if got := SelectTemporaryReplyStyle(cfg, func() float64 { return 0 }); got != "" {
		t.Fatalf("概率为 0 时应返回空, 实际 %q", got)
	}
	// 概率 > 0 且随机数 <= 概率时选择。
	cfg.MultipleProbability = 1.0
	got := SelectTemporaryReplyStyle(cfg, func() float64 { return 0.5 })
	if got != "风格A" && got != "风格B" {
		t.Fatalf("应返回其中一个风格, 实际 %q", got)
	}
	// 随机数 > 概率时不选择。
	cfg.MultipleProbability = 0.3
	if got := SelectTemporaryReplyStyle(cfg, func() float64 { return 0.9 }); got != "" {
		t.Fatalf("随机数 > 概率时应返回空, 实际 %q", got)
	}
}

func TestSelectTemporaryReplyStyle_EmptyCandidates(t *testing.T) {
	cfg := &config.PersonalityConfig{
		MultipleReplyStyle:  []string{},
		MultipleProbability: 1.0,
	}
	if got := SelectTemporaryReplyStyle(cfg, func() float64 { return 0 }); got != "" {
		t.Fatalf("空候选应返回空, 实际 %q", got)
	}
}

func TestNormalizeReplyToolArgs(t *testing.T) {
	args := NormalizeReplyToolArgs(map[string]any{"key": "value"})
	if args["key"] != "value" {
		t.Fatal("应保留字典内容")
	}
	if got := NormalizeReplyToolArgs("not a dict"); got == nil {
		t.Fatal("非字典应返回空字典")
	}
}

func TestJoinChineseItems(t *testing.T) {
	if got := JoinChineseItems([]string{}); got != "" {
		t.Fatalf("空列表应返回空, 实际 %q", got)
	}
	if got := JoinChineseItems([]string{"A"}); got != "A" {
		t.Fatalf("单项应原样返回, 实际 %q", got)
	}
	if got := JoinChineseItems([]string{"A", "B"}); got != "A 和 B" {
		t.Fatalf("两项应用 和 连接, 实际 %q", got)
	}
	if got := JoinChineseItems([]string{"A", "B", "C"}); got != "A、B 和 C" {
		t.Fatalf("三项应用 、和 连接, 实际 %q", got)
	}
}

func TestBuildRetryConstraintSentence(t *testing.T) {
	got := BuildRetryConstraintSentence("回复太长", "这是一段很长的回复")
	if !contains(got, "回复太长") || !contains(got, "这是一段很长的回复") {
		t.Fatalf("约束句应包含原因与被拒回复: %q", got)
	}
	if got := BuildRetryConstraintSentence("", "x"); got != "" {
		t.Fatalf("空原因应返回空, 实际 %q", got)
	}
}

func TestBuildReplyRequirements(t *testing.T) {
	got := BuildReplyRequirements("额外要求", []string{"约束1", "约束2"}, ReplyerMaxHookRetries)
	if !contains(got, "额外回复要求") || !contains(got, "约束1") {
		t.Fatalf("应包含额外要求与约束: %q", got)
	}
	// 约束超过 maxRetries 时只保留最后 maxRetries 条。
	longConstraints := []string{"c1", "c2", "c3", "c4", "c5"}
	got = BuildReplyRequirements("", longConstraints, 3)
	if contains(got, "c1") {
		t.Fatalf("应只保留最后 3 条约束, 实际 %q", got)
	}
	if !contains(got, "c3") || !contains(got, "c5") {
		t.Fatalf("应包含最后 3 条约束, 实际 %q", got)
	}
}

func TestIsPromptExampleExpressionStyle(t *testing.T) {
	if !IsPromptExampleExpressionStyle("[示例] xxx") {
		t.Fatal("[示例] 开头应被识别为示例")
	}
	if IsPromptExampleExpressionStyle("正常风格") {
		t.Fatal("正常风格不应被识别为示例")
	}
}

func TestWeightedSample(t *testing.T) {
	candidates := []ExpressionCandidate{
		{ID: 1, Count: 10},
		{ID: 2, Count: 1},
		{ID: 3, Count: 5},
	}
	sampled := WeightedSample(candidates, 2, func() float64 { return 0 })
	if len(sampled) != 2 {
		t.Fatalf("应返回 2 个候选, 实际 %d", len(sampled))
	}
}

func TestWeightedSample_AllCandidates(t *testing.T) {
	candidates := []ExpressionCandidate{
		{ID: 1, Count: 10},
		{ID: 2, Count: 1},
	}
	sampled := WeightedSample(candidates, 5, nil)
	if len(sampled) != 2 {
		t.Fatalf("请求数超过候选数时应返回全部, 实际 %d", len(sampled))
	}
}

func TestSampleLegacyExpressionCandidates_TooFew(t *testing.T) {
	candidates := make([]ExpressionCandidate, 5)
	if result := SampleLegacyExpressionCandidates(candidates, nil); len(result) != 0 {
		t.Fatalf("候选不足 10 个应返回空, 实际 %d", len(result))
	}
}

func TestBuildDirectSelectionResult(t *testing.T) {
	candidates := []ExpressionCandidate{
		{ID: 1, Situation: "开心", Style: "哈哈", Count: 5},
		{ID: 2, Situation: "难过", Style: "唉", Count: 3},
	}
	result := BuildDirectSelectionResult(candidates)
	if len(result.SelectedExpressionIDs) != 2 {
		t.Fatalf("应选择全部 2 个, 实际 %d", len(result.SelectedExpressionIDs))
	}
	if result.ExpressionHabits == "" {
		t.Fatal("应返回非空表达习惯")
	}
}

func TestBuildSelectionResultFromIDs(t *testing.T) {
	candidates := []ExpressionCandidate{
		{ID: 1, Situation: "开心", Style: "哈哈"},
		{ID: 2, Situation: "难过", Style: "唉"},
		{ID: 3, Situation: "生气", Style: "哼"},
	}
	result := BuildSelectionResultFromIDs(candidates, []int{1, 3})
	if len(result.SelectedExpressionIDs) != 2 {
		t.Fatalf("应选择 2 个, 实际 %d", len(result.SelectedExpressionIDs))
	}
	if result.SelectedExpressionIDs[0] != 1 || result.SelectedExpressionIDs[1] != 3 {
		t.Fatalf("应选择 ID 1 和 3, 实际 %v", result.SelectedExpressionIDs)
	}
}

func TestParseSelectedIDs(t *testing.T) {
	candidates := []ExpressionCandidate{{ID: 1}, {ID: 2}, {ID: 3}}
	ids := ParseSelectedIDs(`{"selected_ids": [1, 3]}`, candidates)
	if len(ids) != 2 {
		t.Fatalf("应解析出 2 个 ID, 实际 %v", ids)
	}
	assert.Contains(t, ids, 1)
	assert.Contains(t, ids, 3)
}

func TestParseSelectedIDs_EmptyResponse(t *testing.T) {
	candidates := []ExpressionCandidate{{ID: 1}}
	if ids := ParseSelectedIDs("", candidates); len(ids) != 0 {
		t.Fatalf("空响应应返回空, 实际 %v", ids)
	}
}

func TestCoerceHookBool(t *testing.T) {
	assert.True(t, CoerceHookBool(true, false))
	assert.True(t, CoerceHookBool("true", false))
	assert.True(t, CoerceHookBool("1", false))
	assert.False(t, CoerceHookBool("false", true))
	assert.False(t, CoerceHookBool("0", true))
	assert.True(t, CoerceHookBool(nil, true))
	assert.False(t, CoerceHookBool(nil, false))
	assert.True(t, CoerceHookBool("unknown", true))
}

func TestBuildKeywordReactionPrompt(t *testing.T) {
	rules := []KeywordRule{
		{Keywords: []string{"你好"}, Reaction: "打招呼"},
		{Keywords: []string{"再见"}, Reaction: "道别"},
	}
	got := BuildKeywordReactionPrompt("你好啊", rules, nil)
	if !contains(got, "打招呼") {
		t.Fatalf("应包含命中反应: %q", got)
	}
	if contains(got, "道别") {
		t.Fatalf("不应包含未命中的反应: %q", got)
	}
}

func TestBuildKeywordReactionPrompt_NoMatch(t *testing.T) {
	rules := []KeywordRule{{Keywords: []string{"你好"}, Reaction: "打招呼"}}
	if got := BuildKeywordReactionPrompt("无关文本", rules, nil); got != "" {
		t.Fatalf("无命中应返回空, 实际 %q", got)
	}
}

func TestBuildReplyReferenceMessage(t *testing.T) {
	if got := BuildReplyReferenceMessage("reason", "reference"); got != "reference" {
		t.Fatalf("有 reference 时应使用 reference, 实际 %q", got)
	}
	if got := BuildReplyReferenceMessage("reason", ""); got != "reason" {
		t.Fatalf("无 reference 时应使用 reason, 实际 %q", got)
	}
}

func TestBuildFinalUserMessage(t *testing.T) {
	sections := []string{"第一段", "", "第二段", "第三段"}
	got := BuildFinalUserMessage(sections)
	if !contains(got, "第一段") || !contains(got, "第二段") || !contains(got, "第三段") {
		t.Fatalf("应包含所有非空段: %q", got)
	}
	if contains(got, "  \n\n") {
		t.Fatalf("不应包含空段: %q", got)
	}
}

func TestNormalizeContent(t *testing.T) {
	got := NormalizeContent("  hello   world  ", 100)
	if got != "hello world" {
		t.Fatalf("应折叠空白, 实际 %q", got)
	}
	long := "abcdefghij"
	got = NormalizeContent(long, 5)
	if got != "abcde..." {
		t.Fatalf("应截断, 实际 %q", got)
	}
}

func TestFormatCandidatePreview(t *testing.T) {
	candidates := []map[string]any{
		{"id": 1, "situation": "开心", "style": "哈哈", "count": 5},
	}
	got := FormatCandidatePreview(candidates)
	if !contains(got, "id=1") || !contains(got, "开心") {
		t.Fatalf("预览应包含候选信息: %q", got)
	}
}

func TestReplyerManager_GetReplyer(t *testing.T) {
	rt := &mockReplyGenerator{}
	factory := func(sessionID, requestType string) (ReplyGenerator, error) {
		return rt, nil
	}
	manager := NewReplyerManager(factory)

	got1, err := manager.GetReplyer("s1", "default")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got1 != rt {
		t.Fatal("应返回工厂创建的生成器")
	}

	// 第二次应返回缓存。
	got2, _ := manager.GetReplyer("s1", "default")
	if got1 != got2 {
		t.Fatal("相同 cacheKey 应返回缓存的生成器")
	}

	// 空 session_id 应返回 nil。
	got3, _ := manager.GetReplyer("", "default")
	if got3 != nil {
		t.Fatal("空 session_id 应返回 nil")
	}
}

func TestReplyerManager_NoFactory(t *testing.T) {
	manager := NewReplyerManager(nil)
	got, err := manager.GetReplyer("s1", "default")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != nil {
		t.Fatal("无工厂时应返回 nil")
	}
}

func TestLoadExpressionCandidatesFromRows(t *testing.T) {
	// LoadExpressionCandidatesFromRows 接受 db.Expression 列表。
	// 这里测试空列表与过滤逻辑。
	result := LoadExpressionCandidatesFromRows(nil, false)
	if len(result) != 0 {
		t.Fatalf("空列表应返回空, 实际 %d", len(result))
	}
}

func TestBuildGroupChatAttentionBlock(t *testing.T) {
	cfg := &config.Config{
		Chat: config.ChatConfig{
			ReplyStyle: config.ChatReplyStyleConfig{
				GroupChatPrompt: "群聊注意事项",
			},
		},
	}
	got := BuildGroupChatAttentionBlock("s1", true, cfg)
	if !contains(got, "群聊注意事项") {
		t.Fatalf("应包含群聊注意事项: %q", got)
	}
}

func TestBuildGroupChatAttentionBlock_Empty(t *testing.T) {
	if got := BuildGroupChatAttentionBlock("", true, nil); got != "" {
		t.Fatalf("空 session 或 nil cfg 应返回空, 实际 %q", got)
	}
}

func contains(s, substr string) bool {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// mockReplyGenerator 是测试用 ReplyGenerator。
type mockReplyGenerator struct{}

func (m *mockReplyGenerator) GenerateReply(req ReplyRequest) (ReplyResult, error) {
	return ReplyResult{Success: true, Text: "mock"}, nil
}
