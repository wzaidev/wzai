package skills

// 本文件把技能整合接到技能库的真实路径上：
// 扫描技能库 → 发现重叠 → 决定谁当伞形 → 执行合并。
//
// 与 consolidation.go 的分工：
//   - consolidation.go：底层判定（审计、相似度、裁决优先级）；
//   - consolidation_apply.go：执行单个动作；
//   - 本文件：把三者串成一次完整的“整合一趟”。
//
// 选择伞形的规则（确定性，不需要模型）：
//   - **用得多的当伞形**：被反复使用的技能说明它更贴近实际工作，
//     合并进它比合并进一本冷门技能更合理；
//   - 用量相同时**名字长的当伞形**：伞形技能应当是更完整的那本，
//     名字长往往意味着覆盖的场景更广；
//   - 最终仍可由模型裁决覆盖（见 PlanConsolidation 的优先级）。

import (
	"fmt"
	"strings"
)

// ConsolidateOptions 控制一次整合。
type ConsolidateOptions struct {
	// SimilarityThreshold 是重叠判定阈值（<=0 用默认 0.6）。
	SimilarityThreshold float64
	// MaxMerges 限制单次最多合并多少对（<=0 不限制）。
	// 一次合并太多会让技能库剧烈变化，回滚困难。
	MaxMerges int
	// DryRun 只出计划不执行。
	DryRun bool
}

// ConsolidateReport 是一次整合的结果报告。
type ConsolidateReport struct {
	// Plan 是将要/已执行的整合计划。
	Plan MergePlan
	// Result 是执行结果（DryRun 时为零值）。
	Result ConsolidationResult
	// Candidates 是发现的重叠候选（供展示）。
	Candidates []OverlapCandidate
}

// Summary 渲染报告摘要。
func (r ConsolidateReport) Summary() string {
	if len(r.Candidates) == 0 {
		return "没有发现重叠的技能。"
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("发现 %d 对疑似重叠的技能：\n", len(r.Candidates)))
	for _, c := range r.Candidates {
		fmt.Fprintf(&b, "  - %s ↔ %s（%s，相似度 %s）\n", c.A, c.B, c.Reason, formatSimilarity(c.Similarity))
	}
	if r.Plan.DryRun {
		return strings.TrimSpace(b.String())
	}
	return strings.TrimSpace(b.String()) + "\n" + r.Result.Summary()
}

// PlanConsolidation 规划一次技能整合。
//
// 流程：
//  1. 扫描技能库（名称、描述、正文、使用量）；
//  2. DetectOverlaps 找出疑似重叠；
//  3. 对每一对决定伞形（用得多 / 名字长的留下），产出 merge 动作；
//  4. 交给 PlanConsolidation 做裁决（模型裁决可覆盖这里的建议）。
//
// modelActions 可为空（纯确定性整合）；非空时它的裁决优先。
func (s *Service) PlanConsolidation(opts ConsolidateOptions, modelActions []Consolidation) (MergePlan, []OverlapCandidate, error) {
	if s == nil {
		return MergePlan{}, nil, fmt.Errorf("技能服务未初始化")
	}
	s.ensureIndex()

	entries := s.List("")
	if len(entries) < 2 {
		return MergePlan{Actions: []Consolidation{}}, nil, nil
	}

	// 取正文（重叠判定需要实质内容，空壳技能不算重叠）。
	bodies := make(map[string]string, len(entries))
	for _, e := range entries {
		if skill, err := s.Get(e.Name); err == nil && skill != nil {
			bodies[e.Name] = skill.Body
		}
	}

	candidates := DetectOverlaps(entries, bodies, opts.SimilarityThreshold)

	// 决定伞形：用量多的留下；用量相同则名字长的留下。
	usage := make(map[string]int, len(entries))
	for _, e := range entries {
		usage[e.Name] = s.UsageOf(e.Name).Count
	}
	umbrellaOf := func(a, b string) (target, from string) {
		if usage[a] != usage[b] {
			if usage[a] > usage[b] {
				return a, b
			}
			return b, a
		}
		if len(a) >= len(b) {
			return a, b
		}
		return b, a
	}

	surviving := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		surviving[e.Name] = struct{}{}
	}

	audit := make([]Consolidation, 0, len(candidates))
	for _, c := range candidates {
		target, from := umbrellaOf(c.A, c.B)
		audit = append(audit, Consolidation{
			Action:   ActionMerge,
			From:     from,
			Into:     target,
			Reason:   c.Reason,
			Evidence: "名称/描述相似度 " + formatSimilarity(c.Similarity),
			Source:   "similarity audit",
		})
	}

	// 合并目标集合必须按**最终方向**计算。
	//
	// 模型可能把方向反过来（审计说 A→B，模型说 B→A）。如果按审计方向
	// 先把 A 从 surviving 里删掉，模型的方向就会因为“目标不存在”而
	// 退化成剪枝——等于模型的裁决被静默丢弃。
	// 所以先算出最终方向（模型优先），再据此更新 surviving。
	finalTargets := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		finalTargets[e.Name] = struct{}{}
	}
	for _, action := range modelActions {
		if action.Action != ActionMerge || action.Into == "" {
			continue
		}
		if _, ok := finalTargets[action.Into]; !ok {
			continue
		}
		delete(finalTargets, action.From)
	}
	for _, action := range audit {
		if action.Action != ActionMerge || action.Into == "" {
			continue
		}
		if _, ok := finalTargets[action.Into]; !ok {
			continue
		}
		// 已经被模型指定方向覆盖的，不再按审计方向删目标。
		if modelOverrides(modelActions, action.From) {
			continue
		}
		delete(finalTargets, action.From)
	}

	plan := PlanConsolidation(modelActions, audit, finalTargets)
	plan.DryRun = opts.DryRun
	if opts.MaxMerges > 0 && len(plan.Actions) > opts.MaxMerges {
		plan.Actions = plan.Actions[:opts.MaxMerges]
	}
	return plan, candidates, nil
}

// modelOverrides 判断模型是否已对某个技能给出裁决。
func modelOverrides(modelActions []Consolidation, from string) bool {
	for _, action := range modelActions {
		if action.From == from {
			return true
		}
	}
	return false
}

// Consolidate 执行一次技能整合（规划 + 执行）。
func (s *Service) Consolidate(opts ConsolidateOptions, modelActions []Consolidation) (ConsolidateReport, error) {
	plan, candidates, err := s.PlanConsolidation(opts, modelActions)
	if err != nil {
		return ConsolidateReport{}, err
	}
	report := ConsolidateReport{Plan: plan, Candidates: candidates}
	if opts.DryRun {
		return report, nil
	}
	result, err := s.ApplyConsolidation(plan)
	report.Result = result
	if err != nil {
		return report, err
	}
	return report, nil
}
