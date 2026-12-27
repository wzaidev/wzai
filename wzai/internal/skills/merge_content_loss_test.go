package skills

// 合并语义的关键不变量测试（consolidation_apply.go / consolidation_service.go）。
//
// 覆盖两件事：
//  1. 合并**不丢内容**：源技能正文必须原样出现在伞形技能里（带来源标题），
//     伞形技能原有正文保留且排在最前，源技能随后被删除；
//  2. DryRun **不写盘**：伞形技能不含源正文，源技能依然独立存在。

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 合并测试用的特征标记：伞形与源各一个，便于断言正文位置与内容。
const (
	umbrellaMarker = "UMBRELLA-MARKER-XYZ"
	sourceMarker   = "SOURCE-MARKER-XYZ"
)

// newMarkerMergeService 建一个含两本重叠技能的服务。
//
// 两本技能描述相同、名称高度相似，因此会被 DetectOverlaps 判为重叠；
// 用量相同时名字长的当伞形，所以 umbrella-name 是伞形、source-name 是被合并方。
func newMarkerMergeService(t *testing.T) *Service {
	t.Helper()
	root := t.TempDir()
	svc := New(root, filepath.Join(root, "..", "skills_state.json"))
	writeConsolidationSkill(t, filepath.Join(root, "ops", "deploy-service", "SKILL.md"),
		"---\nname: deploy-service\ndescription: 部署服务到生产环境的标准流程\nversion: 1.0.0\n---\n\n"+sourceMarker+" 生产部署的补充步骤：灰度、回滚预案。\n")
	writeConsolidationSkill(t, filepath.Join(root, "ops", "deploy-service-production", "SKILL.md"),
		"---\nname: deploy-service-production\ndescription: 部署服务到生产环境的标准流程\nversion: 1.0.0\n---\n\n"+umbrellaMarker+" 部署步骤：打包、发布、验证。\n")
	return svc
}

// TestConsolidationKeepsSourceBody 验证合并不丢内容。
//
// 断言：
//   - 伞形技能正文仍含源正文特征串（内容没丢）；
//   - 伞形技能正文仍含自身原有特征串；
//   - 伞形技能原有内容排在最前，源内容追加在带来源标题的小节里；
//   - 源技能不再作为独立技能存在。
func TestConsolidationKeepsSourceBody(t *testing.T) {
	svc := newMarkerMergeService(t)

	report, err := svc.Consolidate(ConsolidateOptions{}, nil)
	require.NoError(t, err)
	require.Len(t, report.Result.Merged, 1, "应合并 1 本技能: %#v", report.Result)
	assert.Equal(t, "deploy-service", report.Result.Merged[0], "被合并的应是较短的技能名")

	umbrella, err := svc.Get("deploy-service-production")
	require.NoError(t, err, "伞形技能应仍然存在")

	// 关键不变量：源正文必须活下来。
	assert.Contains(t, umbrella.Body, sourceMarker, "源技能正文必须在合并后仍存在（不丢内容）")
	// 伞形技能原有内容必须保留。
	assert.Contains(t, umbrella.Body, umbrellaMarker, "伞形技能原有正文必须保留")

	// 伞形原有内容必须排在最前；源内容追加在其后。
	umbrellaIdx := strings.Index(umbrella.Body, umbrellaMarker)
	sourceIdx := strings.Index(umbrella.Body, sourceMarker)
	require.NotEqual(t, -1, umbrellaIdx, "伞形标记应存在")
	require.NotEqual(t, -1, sourceIdx, "源标记应存在")
	assert.Less(t, umbrellaIdx, sourceIdx, "伞形原有内容必须排在源内容之前")

	// 追加内容必须带来源标题。
	headingIdx := strings.Index(umbrella.Body, "## 合并自：deploy-service")
	require.NotEqual(t, -1, headingIdx, "应带来源标题: %q", umbrella.Body)
	assert.Less(t, umbrellaIdx, headingIdx, "来源标题必须出现在伞形原有内容之后")
	assert.Less(t, headingIdx, sourceIdx, "来源标题必须出现在源正文之前")

	// 源技能必须真的被删除。
	_, err = svc.Get("deploy-service")
	assert.Error(t, err, "源技能应已被删除")
}

// TestConsolidationDryRunWritesNothing 验证 DryRun 完全不写盘。
//
// 断言：伞形技能正文不含源标记（没有写入合并内容），源技能仍然独立存在。
func TestConsolidationDryRunWritesNothing(t *testing.T) {
	svc := newMarkerMergeService(t)

	report, err := svc.Consolidate(ConsolidateOptions{DryRun: true}, nil)
	require.NoError(t, err)
	assert.True(t, report.Plan.DryRun, "计划应标记为 DryRun")
	require.Len(t, report.Plan.Actions, 1, "DryRun 仍应给出计划动作: %#v", report.Plan.Actions)
	assert.Equal(t, 0, report.Result.Applied(), "DryRun 不应执行任何动作")

	umbrella, err := svc.Get("deploy-service-production")
	require.NoError(t, err, "伞形技能应仍然存在")
	assert.NotContains(t, umbrella.Body, sourceMarker, "DryRun 不得写入源正文")
	assert.Contains(t, umbrella.Body, umbrellaMarker, "伞形技能原有正文应保持不变")

	// 源技能必须还在。
	source, err := svc.Get("deploy-service")
	require.NoError(t, err, "DryRun 不得删除源技能")
	assert.Contains(t, source.Body, sourceMarker, "源技能正文应保持不变")
}
