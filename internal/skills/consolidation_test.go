package skills

// 技能整合（Hermes curator 对齐）的单元测试。
//
// 覆盖：
//   - 工具调用审计：合并/剪枝判定、连字符与下划线互换、目标不存在不误判；
//   - 重叠检测：Jaccard 阈值与排序、空壳技能不算重叠；
//   - 计划裁决优先级：模型声明 > 工具审计 > prune fallback；
//   - 执行：正文并入后删除源技能、目标不存在时不误删。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAuditDetectsMergeByReference 验证“被引用 = 被吸收”。
func TestAuditDetectsMergeByReference(t *testing.T) {
	actions := []SkillAction{
		{Action: "update", Name: "deploy-service", Body: "流程已并入 deploy_service umbrella"},
		{Action: "delete", Name: "deploy_service"},
	}
	surviving := map[string]struct{}{"deploy-service": {}}

	out := AuditSkillConsolidation(actions, surviving)
	if len(out) != 1 {
		t.Fatalf("应有 1 条动作，实际 %d: %#v", len(out), out)
	}
	if out[0].Action != ActionMerge {
		t.Fatalf("应判定为 merge，实际 %s", out[0].Action)
	}
	if out[0].From != "deploy_service" || out[0].Into != "deploy-service" {
		t.Fatalf("合并方向不对: %#v", out[0])
	}
	if !strings.Contains(out[0].Evidence, "referenced") {
		t.Fatalf("应记录证据: %q", out[0].Evidence)
	}
}

// TestAuditDetectsMergeWithDashUnderscoreSwap 验证连字符/下划线互换也能匹配。
func TestAuditDetectsMergeWithDashUnderscoreSwap(t *testing.T) {
	actions := []SkillAction{
		{Action: "update", Name: "release_notes", Description: "取代了 release_notes"},
		{Action: "delete", Name: "release-notes"},
	}
	surviving := map[string]struct{}{"release_notes": {}}

	out := AuditSkillConsolidation(actions, surviving)
	if len(out) != 1 || out[0].Action != ActionMerge {
		t.Fatalf("应判定为 merge，实际 %#v", out)
	}
}

// TestAuditPrunesWithoutEvidence 验证没有证据时剪枝。
func TestAuditPrunesWithoutEvidence(t *testing.T) {
	actions := []SkillAction{{Action: "delete", Name: "lonely-skill"}}
	out := AuditSkillConsolidation(actions, map[string]struct{}{})
	if len(out) != 1 || out[0].Action != ActionPrune {
		t.Fatalf("应判定为 prune，实际 %#v", out)
	}
	if out[0].Into != "" {
		t.Fatalf("剪枝不应有合并目标: %#v", out[0])
	}
}

// TestAuditIgnoresMissingTarget 验证目标技能不存在时不误判为合并。
func TestAuditIgnoresMissingTarget(t *testing.T) {
	actions := []SkillAction{
		{Action: "update", Name: "ghost-skill", Body: "引用了 lonely-skill"},
		{Action: "delete", Name: "lonely-skill"},
	}
	// ghost-skill 不在 surviving 里 → 不能作为吸收目标。
	out := AuditSkillConsolidation(actions, map[string]struct{}{})
	if len(out) != 1 || out[0].Action != ActionPrune {
		t.Fatalf("目标不存在时应剪枝而非合并，实际 %#v", out)
	}
}

// TestAuditIgnoresSelfReference 验证对自己动手不算吸收证据。
func TestAuditIgnoresSelfReference(t *testing.T) {
	actions := []SkillAction{
		{Action: "update", Name: "same-skill", Body: "same-skill 的新内容"},
		{Action: "delete", Name: "same-skill"},
	}
	surviving := map[string]struct{}{"same-skill": {}}
	out := AuditSkillConsolidation(actions, surviving)
	if len(out) != 1 || out[0].Action != ActionPrune {
		t.Fatalf("自己引用自己不应算合并，实际 %#v", out)
	}
}

// TestAuditNoDeleteNoOutput 验证没有删除动作时无输出。
func TestAuditNoDeleteNoOutput(t *testing.T) {
	actions := []SkillAction{{Action: "update", Name: "a", Body: "b"}}
	if out := AuditSkillConsolidation(actions, map[string]struct{}{"a": {}}); len(out) != 0 {
		t.Fatalf("无删除动作时应为空，实际 %#v", out)
	}
}

// TestDetectOverlapsFindsSimilar 验证重叠检测。
func TestDetectOverlapsFindsSimilar(t *testing.T) {
	entries := []Entry{
		{Name: "deploy-service", Description: "部署服务到生产环境的标准流程"},
		{Name: "deploy-service-prod", Description: "部署服务到生产环境的标准流程"},
		{Name: "write-blog-post", Description: "写一篇博客文章并发布"},
	}
	bodies := map[string]string{
		"deploy-service":      "步骤一",
		"deploy-service-prod": "步骤二",
		"write-blog-post":     "步骤三",
	}
	out := DetectOverlaps(entries, bodies, 0.6)
	if len(out) != 1 {
		t.Fatalf("应发现 1 对重叠，实际 %d: %#v", len(out), out)
	}
	if out[0].A != "deploy-service" || out[0].B != "deploy-service-prod" {
		t.Fatalf("重叠对不对: %#v", out[0])
	}
	if out[0].Similarity < 0.6 {
		t.Fatalf("相似度过低: %v", out[0].Similarity)
	}
}

// TestDetectOverlapsSkipsEmptyShells 验证两个空壳技能不算重叠。
func TestDetectOverlapsSkipsEmptyShells(t *testing.T) {
	entries := []Entry{
		{Name: "deploy-service", Description: "部署服务"},
		{Name: "deploy-service-prod", Description: "部署服务"},
	}
	out := DetectOverlaps(entries, map[string]string{}, 0.6)
	if len(out) != 0 {
		t.Fatalf("空壳技能不应算重叠，实际 %#v", out)
	}
}

// TestDetectOverlapsSortedBySimilarity 验证按相似度降序。
func TestDetectOverlapsSortedBySimilarity(t *testing.T) {
	entries := []Entry{
		{Name: "alpha", Description: "完全相同的描述文本"},
		{Name: "alpha-two", Description: "完全相同的描述文本"},
		{Name: "beta", Description: "完全相同的描述文本另一种说法"},
	}
	bodies := map[string]string{"alpha": "x", "alpha-two": "y", "beta": "z"}
	out := DetectOverlaps(entries, bodies, 0.5)
	if len(out) < 2 {
		t.Fatalf("应发现多对重叠，实际 %d", len(out))
	}
	for i := 1; i < len(out); i++ {
		if out[i-1].Similarity < out[i].Similarity {
			t.Fatal("应按相似度降序")
		}
	}
}

// TestPlanConsolidationPriority 验证裁决优先级。
func TestPlanConsolidationPriority(t *testing.T) {
	surviving := map[string]struct{}{"umbrella": {}, "other": {}}

	// 模型声明优先于审计。
	audit := []Consolidation{{Action: ActionMerge, From: "a", Into: "other", Source: "tool-call audit"}}
	model := []Consolidation{{Action: ActionMerge, From: "a", Into: "umbrella", Source: "model"}}
	plan := PlanConsolidation(model, audit, surviving)
	if len(plan.Actions) != 1 {
		t.Fatalf("应有 1 条动作，实际 %d", len(plan.Actions))
	}
	if plan.Actions[0].Into != "umbrella" {
		t.Fatalf("模型声明应优先，实际 %#v", plan.Actions[0])
	}

	// 模型指向不存在的伞形 → 回退到审计结果。
	model = []Consolidation{{Action: ActionMerge, From: "a", Into: "missing", Source: "model"}}
	plan = PlanConsolidation(model, audit, surviving)
	if plan.Actions[0].Into != "other" {
		t.Fatalf("目标缺失时应回退到审计，实际 %#v", plan.Actions[0])
	}

	// 模型指向不存在的伞形且无审计 → prune fallback。
	plan = PlanConsolidation(model, nil, surviving)
	if plan.Actions[0].Action != ActionPrune {
		t.Fatalf("无证据时应 prune，实际 %#v", plan.Actions[0])
	}
}

// TestPlanConsolidationModelPruneWins 验证模型明确剪枝时不被审计覆盖。
func TestPlanConsolidationModelPruneWins(t *testing.T) {
	surviving := map[string]struct{}{"umbrella": {}}
	audit := []Consolidation{{Action: ActionMerge, From: "a", Into: "umbrella", Source: "tool-call audit"}}
	model := []Consolidation{{Action: ActionPrune, From: "a", Source: "model"}}
	plan := PlanConsolidation(model, audit, surviving)
	if plan.Actions[0].Action != ActionPrune {
		t.Fatalf("模型剪枝应优先，实际 %#v", plan.Actions[0])
	}
}

// newConsolidationService 建一个带两本技能的服务。
func newConsolidationService(t *testing.T) *Service {
	t.Helper()
	root := t.TempDir()
	svc := New(root, filepath.Join(root, "..", "skills_state.json"))
	writeConsolidationSkill(t, filepath.Join(root, "ops", "deploy-service", "SKILL.md"),
		"---\nname: deploy-service\ndescription: 部署服务\nversion: 1.0.0\n---\n\n部署服务的标准步骤。\n")
	writeConsolidationSkill(t, filepath.Join(root, "ops", "deploy-service-old", "SKILL.md"),
		"---\nname: deploy-service-old\ndescription: 旧的部署流程\nversion: 1.0.0\n---\n\n旧流程的细节。\n")
	return svc
}

// writeConsolidationSkill 写一本技能。
func writeConsolidationSkill(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestApplyConsolidationMergesAndDeletes 验证合并执行。
func TestApplyConsolidationMergesAndDeletes(t *testing.T) {
	svc := newConsolidationService(t)
	plan := MergePlan{Actions: []Consolidation{
		{Action: ActionMerge, From: "deploy-service-old", Into: "deploy-service"},
	}}
	result, err := svc.ApplyConsolidation(plan)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if len(result.Merged) != 1 {
		t.Fatalf("应合并 1 本，实际 %#v", result)
	}

	// 目标技能正文应包含源技能的正文。
	target, err := svc.Get("deploy-service")
	if err != nil {
		t.Fatalf("目标技能应仍存在: %v", err)
	}
	if !strings.Contains(target.Body, "旧流程的细节") {
		t.Fatalf("源正文应被并入: %q", target.Body)
	}
	if !strings.Contains(target.Body, "合并自：deploy-service-old") {
		t.Fatalf("应标注来源: %q", target.Body)
	}
	if !strings.Contains(target.Body, "部署服务的标准步骤") {
		t.Fatalf("原正文应保留: %q", target.Body)
	}

	// 源技能应被删除。
	if _, err := svc.Get("deploy-service-old"); err == nil {
		t.Fatal("源技能应被删除")
	}
}

// TestApplyConsolidationSkipsMissingTarget 验证目标不存在时不误删源。
func TestApplyConsolidationSkipsMissingTarget(t *testing.T) {
	svc := newConsolidationService(t)
	plan := MergePlan{Actions: []Consolidation{
		{Action: ActionMerge, From: "deploy-service-old", Into: "does-not-exist"},
	}}
	result, err := svc.ApplyConsolidation(plan)
	if err != nil {
		t.Fatalf("执行不应整体失败: %v", err)
	}
	if result.Applied() != 0 {
		t.Fatalf("不应有生效动作: %#v", result)
	}
	if len(result.Skipped) != 1 {
		t.Fatalf("应记录 1 个跳过: %#v", result)
	}
	// 源技能必须还在。
	if _, err := svc.Get("deploy-service-old"); err != nil {
		t.Fatalf("源技能不应被删: %v", err)
	}
}

// TestApplyConsolidationPrunes 验证剪枝执行。
func TestApplyConsolidationPrunes(t *testing.T) {
	svc := newConsolidationService(t)
	plan := MergePlan{Actions: []Consolidation{
		{Action: ActionPrune, From: "deploy-service-old"},
	}}
	result, err := svc.ApplyConsolidation(plan)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if len(result.Pruned) != 1 {
		t.Fatalf("应剪枝 1 本，实际 %#v", result)
	}
	if _, err := svc.Get("deploy-service-old"); err == nil {
		t.Fatal("技能应被删除")
	}
}

// TestApplyConsolidationRefusesSelfMerge 验证拒绝自合并。
func TestApplyConsolidationRefusesSelfMerge(t *testing.T) {
	svc := newConsolidationService(t)
	plan := MergePlan{Actions: []Consolidation{
		{Action: ActionMerge, From: "deploy-service", Into: "deploy-service"},
	}}
	result, err := svc.ApplyConsolidation(plan)
	if err != nil {
		t.Fatalf("执行不应整体失败: %v", err)
	}
	if result.Applied() != 0 {
		t.Fatalf("自合并不应生效: %#v", result)
	}
}

// TestMergeBodiesPreservesBoth 验证正文合并保留双方内容。
func TestMergeBodiesPreservesBoth(t *testing.T) {
	out := mergeBodies("目标正文", "源技能", "源正文")
	if !strings.Contains(out, "目标正文") || !strings.Contains(out, "源正文") {
		t.Fatalf("双方正文都应保留: %q", out)
	}
	// 空源正文时只返回目标正文。
	if got := mergeBodies("目标正文", "源技能", "   "); got != "目标正文" {
		t.Fatalf("空源正文应原样返回: %q", got)
	}
	// 空目标正文时只返回源正文。
	if got := mergeBodies("", "源技能", "源正文"); got != "源正文" {
		t.Fatalf("空目标正文应返回源正文: %q", got)
	}
}
