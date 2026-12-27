package replyer

import (
	"sort"
	"strings"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
)

// ExpressionCandidate 是一个表达方式候选。
//
// 对应 Python：maisaka_expression_selector._load_all_expression_candidates 的字典项。
type ExpressionCandidate struct {
	ID        int
	Situation string
	Style     string
	Count     int
}

// ToMap 转换为 map 形式（兼容 Python 的 dict 候选）。
func (c ExpressionCandidate) ToMap() map[string]any {
	return map[string]any{
		"id":        c.ID,
		"situation": c.Situation,
		"style":     c.Style,
		"count":     c.Count,
	}
}

// WeightedSample 对候选列表做加权抽样。
//
// 对应 Python：learners.weighted_sampling.weighted_sample。
// count 越大权重越高；返回最多 num 个候选。
func WeightedSample(candidates []ExpressionCandidate, num int, randFloat func() float64) []ExpressionCandidate {
	if len(candidates) == 0 || num <= 0 {
		return nil
	}
	if randFloat == nil {
		randFloat = defaultRandFloat
	}
	if num >= len(candidates) {
		out := make([]ExpressionCandidate, len(candidates))
		copy(out, candidates)
		return out
	}

	type indexed struct {
		index  int
		weight float64
	}
	weights := make([]indexed, len(candidates))
	totalWeight := 0.0
	for i, candidate := range candidates {
		weight := float64(candidate.Count)
		if weight <= 0 {
			weight = 1
		}
		weights[i] = indexed{index: i, weight: weight}
		totalWeight += weight
	}

	selected := make([]ExpressionCandidate, 0, num)
	used := make(map[int]struct{}, num)
	for len(selected) < num && totalWeight > 0 {
		r := randFloat() * totalWeight
		cumulative := 0.0
		for i, entry := range weights {
			if _, ok := used[i]; ok {
				continue
			}
			cumulative += entry.weight
			if r <= cumulative {
				selected = append(selected, candidates[entry.index])
				used[i] = struct{}{}
				totalWeight -= entry.weight
				break
			}
		}
	}
	return selected
}

// SampleLegacyExpressionCandidates 对应 Python：_sample_legacy_expression_candidates。
//
// 候选不足 10 个时返回空；高频候选（count > 1）与全量候选各自加权抽样后去重。
func SampleLegacyExpressionCandidates(allCandidates []ExpressionCandidate, randFloat func() float64) []ExpressionCandidate {
	if len(allCandidates) < 10 {
		return nil
	}
	highCount := make([]ExpressionCandidate, 0, len(allCandidates))
	for _, candidate := range allCandidates {
		if candidate.Count > 1 {
			highCount = append(highCount, candidate)
		}
	}

	var selectedHigh, selectedRandom []ExpressionCandidate
	if len(highCount) >= 10 {
		selectedHigh = WeightedSample(highCount, min(5, len(highCount)), randFloat)
	}
	selectedRandom = WeightedSample(allCandidates, min(5, len(allCandidates)), randFloat)

	pool := make([]ExpressionCandidate, 0, len(selectedHigh)+len(selectedRandom))
	seen := make(map[int]struct{}, len(pool))
	for _, candidate := range append(append(pool, selectedHigh...), selectedRandom...) {
		if _, ok := seen[candidate.ID]; ok {
			continue
		}
		seen[candidate.ID] = struct{}{}
		pool = append(pool, candidate)
	}
	return pool
}

// FilterExpressionCandidates 按配置过滤表达候选。
//
// 对应 Python：_load_all_expression_candidates 的过滤逻辑。
func FilterExpressionCandidates(candidates []ExpressionCandidate, cfg *config.ExpressionConfig) []ExpressionCandidate {
	if cfg == nil {
		return candidates
	}
	out := make([]ExpressionCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		style := NormalizeExpressionStyle(candidate.Style)
		if style == "" || IsPromptExampleExpressionStyle(style) {
			continue
		}
		out = append(out, ExpressionCandidate{
			ID:        candidate.ID,
			Situation: strings.TrimSpace(candidate.Situation),
			Style:     style,
			Count:     candidate.Count,
		})
	}
	return out
}

// LoadExpressionCandidatesFromRows 把数据库 Expression 记录转换为候选列表。
//
// 对应 Python：_load_all_expression_candidates 的数据库读取部分。
// 这里只做内存转换，数据库查询由调用方完成。
func LoadExpressionCandidatesFromRows(rows []db.Expression, checkedOnly bool) []ExpressionCandidate {
	out := make([]ExpressionCandidate, 0, len(rows))
	for _, row := range rows {
		style := NormalizeExpressionStyle(row.Style)
		if style == "" || IsPromptExampleExpressionStyle(style) {
			continue
		}
		if row.Situation == "" {
			continue
		}
		if checkedOnly && (!row.Checked || row.ModifiedBy == nil || *row.ModifiedBy != db.ModifiedByUser) {
			continue
		}
		count := row.Count
		if count == 0 {
			count = 1
		}
		out = append(out, ExpressionCandidate{
			ID:        int(row.ID),
			Situation: strings.TrimSpace(row.Situation),
			Style:     style,
			Count:     count,
		})
	}
	return out
}

// BuildDirectSelectionResult 直接使用全部候选构建选择结果。
//
// 对应 Python：_build_direct_selection_result。
func BuildDirectSelectionResult(candidates []ExpressionCandidate) SelectionResult {
	ids := make([]int, 0, len(candidates))
	expressions := make([]map[string]any, 0, len(candidates))
	for _, candidate := range candidates {
		ids = append(ids, candidate.ID)
		expressions = append(expressions, candidate.ToMap())
	}
	return SelectionResult{
		ExpressionHabits:      BuildExpressionHabitsBlock(expressions),
		SelectedExpressionIDs: ids,
		SelectedExpressions:   expressions,
	}
}

// BuildSelectionResultFromIDs 根据候选与已选 ID 构建选择结果。
//
// 对应 Python：_build_selection_result_from_ids。
func BuildSelectionResultFromIDs(candidates []ExpressionCandidate, selectedIDs []int) SelectionResult {
	candidateMap := make(map[int]ExpressionCandidate, len(candidates))
	for _, candidate := range candidates {
		candidateMap[candidate.ID] = candidate
	}
	expressions := make([]map[string]any, 0, len(selectedIDs))
	for _, id := range selectedIDs {
		if candidate, ok := candidateMap[id]; ok {
			expressions = append(expressions, candidate.ToMap())
		}
	}
	return SelectionResult{
		ExpressionHabits:      BuildExpressionHabitsBlock(expressions),
		SelectedExpressionIDs: selectedIDs,
		SelectedExpressions:   expressions,
	}
}

// ParseSelectedIDs 解析子代理返回的 JSON 文本为已选 ID 列表。
//
// 对应 Python：_parse_selected_ids。rawResponse 是模型输出文本。
func ParseSelectedIDs(rawResponse string, candidates []ExpressionCandidate) []int {
	trimmed := strings.TrimSpace(rawResponse)
	if trimmed == "" {
		return nil
	}
	candidateMap := make(map[int]struct{}, len(candidates))
	for _, candidate := range candidates {
		candidateMap[candidate.ID] = struct{}{}
	}

	ids := parseSelectedIDsFromJSON(trimmed, candidateMap)
	sort.SliceStable(ids, func(i, j int) bool { return false })
	return ids
}

// RenderTargetAtComponent 渲染目标消息中的 @ 组件。
//
// 对应 Python：BaseMaisakaReplyGenerator._render_target_at_component。
func RenderTargetAtComponent(component *datamodel.AtComponent) string {
	if component == nil {
		return ""
	}
	if component.TargetUserCardname != nil && *component.TargetUserCardname != "" {
		return "@" + *component.TargetUserCardname
	}
	if component.TargetUserNickname != nil && *component.TargetUserNickname != "" {
		return "@" + *component.TargetUserNickname
	}
	return strings.TrimSpace("@" + component.TargetUserID)
}

// NormalizeContent 规范化内容：折叠空白并按长度截断。
//
// 对应 Python：BaseMaisakaReplyGenerator._normalize_content。
func NormalizeContent(content string, limit int) string {
	normalized := strings.Join(strings.Fields(content), " ")
	if limit <= 0 {
		limit = 500
	}
	if len([]rune(normalized)) > limit {
		return string([]rune(normalized)[:limit]) + "..."
	}
	return normalized
}

// BuildTargetMessageContent 从消息组件构建目标消息内容。
//
// 对应 Python：BaseMaisakaReplyGenerator._build_target_message_content。
func BuildTargetMessageContent(replyMessage *datamodel.SessionMessage) string {
	if replyMessage == nil || replyMessage.RawMessage == nil {
		return ""
	}
	parts := make([]string, 0, len(replyMessage.RawMessage.Components))
	for _, component := range replyMessage.RawMessage.Components {
		if component == nil {
			continue
		}
		switch c := component.(type) {
		case *datamodel.TextComponent:
			if c.Text != "" {
				parts = append(parts, c.Text)
			}
		case *datamodel.ReplyComponent:
			continue
		case *datamodel.AtComponent:
			if rendered := RenderTargetAtComponent(c); rendered != "" {
				parts = append(parts, rendered)
			}
		case *datamodel.ImageComponent:
			content := strings.TrimSpace(c.Content)
			if content != "" {
				parts = append(parts, content)
			} else {
				parts = append(parts, "[图片，识别中.....]")
			}
		case *datamodel.EmojiComponent:
			content := strings.TrimSpace(c.Content)
			if content != "" {
				parts = append(parts, content)
			} else {
				parts = append(parts, "[表情包]")
			}
		case *datamodel.VoiceComponent:
			content := strings.TrimSpace(c.Content)
			if content != "" {
				parts = append(parts, content)
			} else {
				parts = append(parts, "[语音消息]")
			}
		}
	}
	normalized := strings.TrimSpace(strings.Join(parts, " "))
	if normalized != "" {
		return normalized
	}
	if replyMessage.ProcessedPlainText != nil {
		return strings.TrimSpace(*replyMessage.ProcessedPlainText)
	}
	return ""
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
