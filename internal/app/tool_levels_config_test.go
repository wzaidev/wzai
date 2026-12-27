package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/authz"
)

// TestApplyToolLevelConfigAppliesAndReplaces 验证 TOML 值解析后的配置热重载语义。
func TestApplyToolLevelConfigAppliesAndReplaces(t *testing.T) {
	policy := authz.NewPolicy()
	require.Equal(t, authz.LevelOperator, policy.ToolLevelOf("note_add"))

	applyToolLevelConfig(policy, map[string]string{
		"note_add":        "admin",
		"server_a__reply": "operator",
	})
	assert.Equal(t, authz.LevelAdmin, policy.ToolLevelOf("note_add"))
	assert.Equal(t, authz.LevelOperator, policy.ToolLevelOf("server_a__reply"))

	// 热重载删掉配置键：note_add 回到内置 operator；MCP 键没有内置级别则回落开放。
	applyToolLevelConfig(policy, nil)
	assert.Equal(t, authz.LevelOperator, policy.ToolLevelOf("note_add"))
	assert.Equal(t, authz.LevelOpen, policy.ToolLevelOf("server_a__reply"))
}

// TestApplyToolLevelConfigSurvivesMCPRegistrationOrder 钉住 buildWiring 的真实顺序：
// TOML 先应用，MCP EnsureInitialized 后登记显式开放，配置不得被晚到登记覆盖。
func TestApplyToolLevelConfigSurvivesMCPRegistrationOrder(t *testing.T) {
	policy := authz.NewPolicy()
	const key = "server_a__reply"
	applyToolLevelConfig(policy, map[string]string{key: "admin"})

	// 与 buildWiring 的 mcp.SetToolAuthzRegistrar 回调完全相同。
	policy.SetToolLevel(key, authz.LevelOpen)
	assert.Equal(t, authz.LevelAdmin, policy.ToolLevelOf(key))

	applyToolLevelConfig(policy, nil)
	assert.Equal(t, authz.LevelOpen, policy.ToolLevelOf(key))
}
