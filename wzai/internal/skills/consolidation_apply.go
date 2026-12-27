package skills

// 本文件实现整合计划的**执行**（把合并动作真正落到技能库）。
//
// 与 consolidation.go 的分工：
//   - consolidation.go：发现重叠 + 裁决（只产出计划）；
//   - 本文件：执行计划（改写正文 + 删除被合并的技能）。
//
// 执行原则（保守优先）：
//   - 合并时**保留被合并技能的全部正文**（追加到伞形技能末尾），
//     不丢内容——技能正文是 agent 的操作规程，丢了就等于忘了怎么做；
//   - 追加时加清晰的分节标题，标明来源技能名；
//   - 目标技能不存在 → 跳过并报告，绝不误删；
//   - 任一步失败 → 中止后续动作并返回已执行的结果。

import (
	"fmt"
	"strings"
)

// ConsolidationResult 是一次整合执行的结果。
type ConsolidationResult struct {
	// Merged 是成功合并的技能名（From）。
	Merged []string
	// Pruned 是成功删除（无合并目标）的技能名。
	Pruned []string
	// Skipped 是被跳过的动作（原因见 SkippedReasons）。
	Skipped []string
	// SkippedReasons 是跳过原因（与 Skipped 一一对应）。
	SkippedReasons []string
}

// Applied 返回实际生效的动作数。
func (r ConsolidationResult) Applied() int {
	return len(r.Merged) + len(r.Pruned)
}

// Summary 渲染执行摘要。
func (r ConsolidationResult) Summary() string {
	parts := make([]string, 0, 3)
	if len(r.Merged) > 0 {
		parts = append(parts, fmt.Sprintf("合并 %d 本技能", len(r.Merged)))
	}
	if len(r.Pruned) > 0 {
		parts = append(parts, fmt.Sprintf("删除 %d 本重复技能", len(r.Pruned)))
	}
	if len(r.Skipped) > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d 个动作", len(r.Skipped)))
	}
	if len(parts) == 0 {
		return "没有可执行的整合动作。"
	}
	return strings.Join(parts, "，") + "。"
}

// ApplyConsolidation 执行整合计划。
//
// 合并语义：把 From 的正文作为一个带来源标题的小节追加到 Into 的正文末尾，
// 然后删除 From。这样伞形技能既保留原规程，又不会丢掉细节。
func (s *Service) ApplyConsolidation(plan MergePlan) (ConsolidationResult, error) {
	result := ConsolidationResult{}
	if s == nil {
		return result, fmt.Errorf("技能服务未初始化")
	}
	s.ensureIndex()

	for _, action := range plan.Actions {
		switch action.Action {
		case ActionMerge:
			if err := s.mergeSkill(action.From, action.Into); err != nil {
				result.Skipped = append(result.Skipped, action.From)
				result.SkippedReasons = append(result.SkippedReasons, err.Error())
				continue
			}
			result.Merged = append(result.Merged, action.From)
		case ActionPrune:
			if err := s.Delete(action.From); err != nil {
				result.Skipped = append(result.Skipped, action.From)
				result.SkippedReasons = append(result.SkippedReasons, err.Error())
				continue
			}
			result.Pruned = append(result.Pruned, action.From)
		default:
			result.Skipped = append(result.Skipped, action.From)
			result.SkippedReasons = append(result.SkippedReasons, "未知动作: "+string(action.Action))
		}
	}
	return result, nil
}

// mergeSkill 把 from 的正文并入 into，然后删除 from。
func (s *Service) mergeSkill(from, into string) error {
	from = strings.TrimSpace(from)
	into = strings.TrimSpace(into)
	if from == "" || into == "" {
		return fmt.Errorf("合并动作缺少技能名")
	}
	if from == into {
		return fmt.Errorf("不能把技能 %q 合并到自身", from)
	}
	source := s.lookup(from)
	if source == nil {
		return fmt.Errorf("源技能 %q 不存在", from)
	}
	target := s.lookup(into)
	if target == nil {
		// 目标不存在时绝不能删源——宁可什么都不做。
		return fmt.Errorf("目标技能 %q 不存在，跳过合并", into)
	}

	mergedBody := mergeBodies(target.Body, source.Name, source.Body)
	body := mergedBody
	if _, err := s.Update(into, UpdateInput{Body: &body}); err != nil {
		return fmt.Errorf("写入合并内容到 %q 失败: %w", into, err)
	}
	if err := s.Delete(from); err != nil {
		return fmt.Errorf("删除已合并的技能 %q 失败: %w", from, err)
	}
	return nil
}

// mergeBodies 把源技能正文追加到目标正文末尾。
//
// 追加时加清晰的分节标题，让 agent 能看出哪部分是原规程、哪部分是从
// 别的技能合并来的。
func mergeBodies(targetBody, sourceName, sourceBody string) string {
	targetBody = strings.TrimSpace(targetBody)
	sourceBody = strings.TrimSpace(sourceBody)
	if sourceBody == "" {
		return targetBody
	}
	if targetBody == "" {
		return sourceBody
	}
	return targetBody + "\n\n## 合并自：" + sourceName + "\n\n" + sourceBody
}
