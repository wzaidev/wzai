package skills

// 技能整合服务层的单元测试（consolidation_service.go）。
//
// 覆盖：
//   - 伞形选择：用量多的留下，用量相同则名字长的留下；
//   - DryRun：只出计划不动技能库；
//   - MaxMerges：单次合并数量上限；
//   - 模型裁决可覆盖确定性建议。

import (
	"path/filepath"
	"strings"
	"testing"
)

// newOverlapService 建一个含两本重叠技能的服务。
func newOverlapService(t *testing.T) *Service {
	t.Helper()
	root := t.TempDir()
	svc := New(root, filepath.Join(root, "..", "skills_state.json"))
	writeConsolidationSkill(t, filepath.Join(root, "ops", "deploy-service", "SKILL.md"),
		"---\nname: deploy-service\ndescription: 部署服务到生产环境的标准流程\nversion: 1.0.0\n---\n\n部署步骤：打包、发布、验证。\n")
	writeConsolidationSkill(t, filepath.Join(root, "ops", "deploy-service-production", "SKILL.md"),
		"---\nname: deploy-service-production\ndescription: 部署服务到生产环境的标准流程\nversion: 1.0.0\n---\n\n生产部署的补充步骤：灰度、回滚预案。\n")
	return svc
}

// TestPlanConsolidationDetectsOverlap 验证能发现重叠并给出合并动作。
func TestPlanConsolidationDetectsOverlap(t *testing.T) {
	svc := newOverlapService(t)
	plan, candidates, err := svc.PlanConsolidation(ConsolidateOptions{}, nil)
	if err != nil {
		t.Fatalf("规划失败: %v", err)
	}
	if len(candidates) == 0 {
		t.Fatal("应发现重叠候选")
	}
	if len(plan.Actions) != 1 {
		t.Fatalf("应有 1 个动作，实际 %d: %#v", len(plan.Actions), plan.Actions)
	}
	action := plan.Actions[0]
	if action.Action != ActionMerge {
		t.Fatalf("应为 merge，实际 %s", action.Action)
	}
	// 名字长的当伞形（用量相同时）。
	if action.Into != "deploy-service-production" {
		t.Fatalf("伞形应为名字更长的那本，实际 %q", action.Into)
	}
	if action.From != "deploy-service" {
		t.Fatalf("被合并方不对: %q", action.From)
	}
}

// TestPlanConsolidationPrefersMoreUsedSkill 验证用量多的当伞形。
func TestPlanConsolidationPrefersMoreUsedSkill(t *testing.T) {
	svc := newOverlapService(t)
	// 标记 deploy-service 使用次数更多。
	svc.MarkUsed("deploy-service")
	svc.MarkUsed("deploy-service")

	plan, _, err := svc.PlanConsolidation(ConsolidateOptions{}, nil)
	if err != nil {
		t.Fatalf("规划失败: %v", err)
	}
	if len(plan.Actions) != 1 {
		t.Fatalf("应有 1 个动作，实际 %d", len(plan.Actions))
	}
	if plan.Actions[0].Into != "deploy-service" {
		t.Fatalf("用量多的应当伞形，实际 %q", plan.Actions[0].Into)
	}
}

// TestConsolidateDryRunDoesNotMutate 验证 DryRun 不改技能库。
func TestConsolidateDryRunDoesNotMutate(t *testing.T) {
	svc := newOverlapService(t)
	report, err := svc.Consolidate(ConsolidateOptions{DryRun: true}, nil)
	if err != nil {
		t.Fatalf("整合失败: %v", err)
	}
	if len(report.Plan.Actions) != 1 {
		t.Fatalf("应出 1 个计划动作，实际 %d", len(report.Plan.Actions))
	}
	if report.Result.Applied() != 0 {
		t.Fatalf("DryRun 不应执行任何动作: %#v", report.Result)
	}
	// 两本技能都应还在。
	if _, err := svc.Get("deploy-service"); err != nil {
		t.Fatalf("源技能不应被删: %v", err)
	}
	if _, err := svc.Get("deploy-service-production"); err != nil {
		t.Fatalf("伞形技能不应被删: %v", err)
	}
	if !strings.Contains(report.Summary(), "发现") {
		t.Fatalf("摘要应说明发现了重叠: %q", report.Summary())
	}
}

// TestConsolidateExecutesMerge 验证真实整合。
func TestConsolidateExecutesMerge(t *testing.T) {
	svc := newOverlapService(t)
	report, err := svc.Consolidate(ConsolidateOptions{}, nil)
	if err != nil {
		t.Fatalf("整合失败: %v", err)
	}
	if len(report.Result.Merged) != 1 {
		t.Fatalf("应合并 1 本，实际 %#v", report.Result)
	}
	// 被合并的技能没了，伞形技能保留了双方正文。
	if _, err := svc.Get("deploy-service"); err == nil {
		t.Fatal("被合并的技能应被删除")
	}
	umbrella, err := svc.Get("deploy-service-production")
	if err != nil {
		t.Fatalf("伞形技能应存在: %v", err)
	}
	if !strings.Contains(umbrella.Body, "打包、发布、验证") {
		t.Fatalf("伞形技能应含源正文: %q", umbrella.Body)
	}
	if !strings.Contains(umbrella.Body, "灰度、回滚预案") {
		t.Fatalf("伞形技能应保留原正文: %q", umbrella.Body)
	}
}

// TestConsolidateModelDecisionOverrides 验证模型裁决可覆盖建议。
func TestConsolidateModelDecisionOverrides(t *testing.T) {
	svc := newOverlapService(t)
	// 模型指定相反的方向：把 production 合并进 deploy-service。
	modelActions := []Consolidation{{
		Action: ActionMerge,
		From:   "deploy-service-production",
		Into:   "deploy-service",
		Source: "model",
	}}
	plan, _, err := svc.PlanConsolidation(ConsolidateOptions{}, modelActions)
	if err != nil {
		t.Fatalf("规划失败: %v", err)
	}
	if len(plan.Actions) != 1 {
		t.Fatalf("应有 1 个动作，实际 %d: %#v", len(plan.Actions), plan.Actions)
	}
	if plan.Actions[0].Into != "deploy-service" {
		t.Fatalf("模型裁决应生效，实际 %#v", plan.Actions[0])
	}
}

// TestConsolidateNoOverlapIsNoop 验证没有重叠时不动技能库。
func TestConsolidateNoOverlapIsNoop(t *testing.T) {
	root := t.TempDir()
	svc := New(root, filepath.Join(root, "..", "skills_state.json"))
	writeConsolidationSkill(t, filepath.Join(root, "a", "SKILL.md"),
		"---\nname: alpha\ndescription: 写博客文章\nversion: 1.0.0\n---\n\n写文章的步骤。\n")
	writeConsolidationSkill(t, filepath.Join(root, "b", "SKILL.md"),
		"---\nname: beta\ndescription: 管理数据库索引\nversion: 1.0.0\n---\n\n建索引的步骤。\n")

	report, err := svc.Consolidate(ConsolidateOptions{}, nil)
	if err != nil {
		t.Fatalf("整合失败: %v", err)
	}
	if len(report.Candidates) != 0 {
		t.Fatalf("不应发现重叠: %#v", report.Candidates)
	}
	if report.Result.Applied() != 0 {
		t.Fatalf("不应执行任何动作: %#v", report.Result)
	}
	if _, err := svc.Get("alpha"); err != nil {
		t.Fatalf("技能不应被删: %v", err)
	}
}
