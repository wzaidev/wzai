package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToolRegistrySyncReplacesSnapshotAndDropsInvalidSpecs 验证目录同步不是只增不减，
// 且一条非法声明不会阻断其他有效声明或留下同名旧 schema。
func TestToolRegistrySyncReplacesSnapshotAndDropsInvalidSpecs(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(Spec{
		Name: "alpha", Description: "old alpha", Visibility: VisibilityDeferred,
		ProviderType: "plugin",
	}))
	require.NoError(t, registry.Register(Spec{
		Name: "retired", Description: "old retired", Visibility: VisibilityDeferred,
		ProviderType: "plugin",
	}))
	require.Equal(t, []string{"alpha", "retired"}, registry.Discover([]string{"retired", "alpha"}))

	errs := registry.Sync([]Spec{
		{
			Name: "alpha", Description: "new alpha", Visibility: VisibilityDeferred,
			ProviderType: "plugin",
		},
		{
			Name: "retired", Description: "malformed replacement", Visibility: VisibilityDeferred,
			ProviderType: "plugin",
			Parameters:   map[string]any{"type": "array"},
		},
		{
			Name: "beta", Description: "new beta", Visibility: VisibilityDeferred,
			ProviderType: "mcp",
		},
	})
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "retired")

	listed := registry.List()
	require.Len(t, listed, 2)
	assert.Equal(t, "alpha", listed[0].Name, "保留工具应维持原注册顺序")
	assert.Equal(t, "new alpha", listed[0].Description)
	assert.Equal(t, "beta", listed[1].Name, "新工具应按快照顺序追加")
	_, ok := registry.Get("retired")
	assert.False(t, ok, "非法更新不得让同名旧声明残留")

	// 已消失的工具清除发现状态；未消失的工具不会被重复标记为新发现。
	assert.Empty(t, registry.Discover([]string{"alpha"}))
	assert.Equal(t, []string{"beta"}, registry.Discover([]string{"beta"}))
}
