package authz

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestApplyToolLevelsReplacesConfiguredKeys 验证配置驱动的工具级别可整体撤销。
//
// 这是配置热重载的关键语义：从配置里删掉一行后，旧覆盖不能残留；
// 未被配置覆盖的内置工具必须回到内置级别。
func TestApplyToolLevelsReplacesConfiguredKeys(t *testing.T) {
	p := NewPolicy()

	// 内置默认：note_add 是 operator。
	require.Equal(t, LevelOperator, p.ToolLevelOf("note_add"))

	// 第一轮配置：提升 note_add，并把 MCP 完整名提升为 admin。
	p.ApplyToolLevels(map[string]ToolLevel{
		"note_add":        LevelAdmin,
		"server_a__reply": LevelAdmin,
	})
	assert.Equal(t, LevelAdmin, p.ToolLevelOf("note_add"))
	assert.Equal(t, LevelAdmin, p.ToolLevelOf("server_a__reply"))

	// 第二轮配置：删掉 note_add，只保留 MCP 键。
	// note_add 必须回到内置 operator；MCP 覆盖仍生效。
	p.ApplyToolLevels(map[string]ToolLevel{
		"server_a__reply": LevelOperator,
	})
	assert.Equal(t, LevelOperator, p.ToolLevelOf("note_add"))
	assert.Equal(t, LevelOperator, p.ToolLevelOf("server_a__reply"))

	// 空配置撤销全部配置覆盖；内置工具仍可读。
	p.ApplyToolLevels(nil)
	assert.Equal(t, LevelOperator, p.ToolLevelOf("note_add"))
	// MCP 键没有内置级别，回落后按“未登记默认开放”的既有口径开放；
	// 但不能再伪装成上一轮配置里的 operator。
	assert.Equal(t, LevelOpen, p.ToolLevelOf("server_a__reply"))
}

// TestApplyToolLevelsDoesNotUndoMCPOpenRegistration 验证不同来源不互相撤销：
// MCP 登记用 SetToolLevel，配置撤销只删 configuredToolLevels 的键。
func TestApplyToolLevelsDoesNotUndoMCPOpenRegistration(t *testing.T) {
	p := NewPolicy()
	const key = "server_a__tool"

	p.SetToolLevel(key, LevelOpen)
	p.ApplyToolLevels(map[string]ToolLevel{
		key: LevelAdmin,
	})
	assert.Equal(t, LevelAdmin, p.ToolLevelOf(key))

	// 用户从配置里删掉该键后，MCP 的显式开放登记保留。
	p.ApplyToolLevels(nil)
	assert.Equal(t, LevelOpen, p.ToolLevelOf(key))
	require.True(t, p.IsToolRegistered(key))
}

// TestConfiguredToolLevelWinsWhenDynamicRegistrationArrivesLater 复现生产启动顺序：
// 先应用 TOML，再初始化 MCP 并登记显式开放。晚到的动态登记不能降低运维配置。
func TestConfiguredToolLevelWinsWhenDynamicRegistrationArrivesLater(t *testing.T) {
	p := NewPolicy()
	const key = "server_a__tool"

	p.ApplyToolLevels(map[string]ToolLevel{key: LevelAdmin})
	// MCP EnsureInitialized / 重连在配置应用之后触发 SetToolLevel(open)。
	p.SetToolLevel(key, LevelOpen)
	assert.Equal(t, LevelAdmin, p.ToolLevelOf(key),
		"动态显式开放不得覆盖已配置的 admin（否则启动后配置静默失效）")

	// 运维删除配置后，才回落到 MCP 的动态显式开放。
	p.ApplyToolLevels(nil)
	assert.Equal(t, LevelOpen, p.ToolLevelOf(key))
}

// TestDynamicToolLevelRestoresOverBaselineAfterConfigRemoval 验证完整的来源优先级：
// configured > dynamic > baseline。内置键被运行时显式调整后，配置撤销应恢复
// 动态值，而不是跳过动态来源直接回内置表。
func TestDynamicToolLevelRestoresOverBaselineAfterConfigRemoval(t *testing.T) {
	p := NewPolicy()
	p.SetToolLevel("note_add", LevelAdmin)
	p.ApplyToolLevels(map[string]ToolLevel{"note_add": LevelOperator})
	require.Equal(t, LevelOperator, p.ToolLevelOf("note_add"))

	p.ApplyToolLevels(nil)
	assert.Equal(t, LevelAdmin, p.ToolLevelOf("note_add"))
}

// TestApplyToolLevelsIgnoresBlankKeys 验证空白键不进入权限表。
func TestApplyToolLevelsIgnoresBlankKeys(t *testing.T) {
	p := NewPolicy()
	p.ApplyToolLevels(map[string]ToolLevel{
		"  ": LevelAdmin,
	})
	require.False(t, p.IsToolRegistered(""), "空白键不得登记")
	assert.False(t, p.IsToolRegistered("   "))
}
