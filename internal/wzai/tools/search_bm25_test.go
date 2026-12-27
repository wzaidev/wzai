package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deferredSearchSpec 构造只用于检索测试的工具声明。
func deferredSearchSpec(name, description string) Spec {
	return Spec{
		Name:        name,
		Description: description,
		Visibility:  VisibilityDeferred,
		Stage:       StageAction,
		Parameters:  map[string]any{"type": "object"},
	}
}

// TestSearchBM25RanksIntentBeforeIncidentalTerms 验证稀有意图词优先于“碰巧包含常见词”的工具。
func TestSearchBM25RanksIntentBeforeIncidentalTerms(t *testing.T) {
	registry := NewToolRegistry()
	// 故意先注册“碰巧含 email 的 incident”工具：旧实现按注册顺序会先返回它。
	require.NoError(t, registry.Register(deferredSearchSpec(
		"incident_update", "Update incident email contact fields",
	)))
	require.NoError(t, registry.Register(deferredSearchSpec(
		"gmail_send_email", "Send email through a Gmail account",
	)))

	matched := registry.Search("gmail email", 1)
	require.Len(t, matched, 1)
	assert.Equal(t, "gmail_send_email", matched[0].Name,
		"gmail 是最高 IDF 的意图词；只共享 email 的 incident 工具不应挤掉它")
}

// TestSearchBM25RequiresCoverageForLongQueries 验证长查询不能只靠一个常见词冒充命中。
func TestSearchBM25RequiresCoverageForLongQueries(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(deferredSearchSpec(
		"workflow_rerun", "Rerun a workflow run shell",
	)))
	require.NoError(t, registry.Register(deferredSearchSpec(
		"code_execute", "Run shell command execute code python",
	)))

	matched := registry.Search("run shell command execute code python", 5)
	require.Len(t, matched, 1)
	assert.Equal(t, "code_execute", matched[0].Name,
		"workflow_rerun 只共享 run；长查询应要求可回答词覆盖率达到一半")
}

// TestSearchBM25UnknownIntentReturnsNothing 验证未知意图词不会退化成“随便返回一个工具”。
func TestSearchBM25UnknownIntentReturnsNothing(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(deferredSearchSpec("gmail_send_email", "Send email through Gmail")))
	assert.Empty(t, registry.Search("gmail nonexistentintent", 5))
}

// TestSearchBM25ExactNameKeepsCompatibility 验证精确名称永远可直接发现。
func TestSearchBM25ExactNameKeepsCompatibility(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(deferredSearchSpec(
		"gmail_send_email", "Send email through Gmail",
	)))
	require.NoError(t, registry.Register(deferredSearchSpec(
		"incident_update", "Update incident email contact fields",
	)))

	matched := registry.Search("incident_update", 5)
	require.Len(t, matched, 1)
	assert.Equal(t, "incident_update", matched[0].Name)
}

// TestSearchBM25ShortQueryAndLimitSemantics 验证短查询与 limit<=0 的既有语义。
func TestSearchBM25ShortQueryAndLimitSemantics(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(deferredSearchSpec("issues_list", "List issues in a project")))
	require.NoError(t, registry.Register(deferredSearchSpec("issues_create", "Create issues in a project")))

	matched := registry.Search("issues", 0)
	assert.Len(t, matched, 2, "短查询不应被过度收紧，limit<=0 仍不限量")
	assert.Equal(t, "issues_list", matched[0].Name)
	assert.Equal(t, "issues_create", matched[1].Name)
}

// TestSearchBM25TieKeepsRegistrationOrder 验证同分时稳定且不抖动。
func TestSearchBM25TieKeepsRegistrationOrder(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(deferredSearchSpec("first_tool", "shared intent")))
	require.NoError(t, registry.Register(deferredSearchSpec("second_tool", "shared intent")))

	matched := registry.Search("shared", 5)
	require.Len(t, matched, 2)
	assert.Equal(t, "first_tool", matched[0].Name)
	assert.Equal(t, "second_tool", matched[1].Name)
}

// TestSearchBM25CJKDescriptionUsesUnigrams 验证中文描述可用子词命中，
// 不会因为整段中文被当成一个 token 而搜不到。
func TestSearchBM25CJKDescriptionUsesUnigrams(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(deferredSearchSpec("demo_weather", "查询指定城市的天气")))

	matched := registry.Search("天气", 5)
	require.Len(t, matched, 1)
	assert.Equal(t, "demo_weather", matched[0].Name)
}

// TestSearchBM25EmptyQueryStillBrowsesCatalog 验证空查询仍能浏览 deferred 目录。
func TestSearchBM25EmptyQueryStillBrowsesCatalog(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(deferredSearchSpec("tool_a", "first")))
	require.NoError(t, registry.Register(deferredSearchSpec("tool_b", "second")))
	assert.Len(t, registry.Search("", 10), 2)
}
