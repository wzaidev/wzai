package wzai

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebuiBridgeWiresExternalPluginPermissions(t *testing.T) {
	dir := t.TempDir()
	rt, err := Start(Options{CWD: dir, BuiltinPlugins: nil, Logger: discardLogger()})
	require.NoError(t, err)
	defer func() {
		rt.Stop("test")
		rt.Wait()
	}()

	bridge := rt.webuiBridge()
	require.NotNil(t, bridge)
	require.NotNil(t, bridge.ExternalPlugins)
	require.NotNil(t, bridge.GrantPluginPermissions)
	require.NotNil(t, bridge.RevokePluginPermissions)
	require.NotNil(t, bridge.ReloadExternalPlugins)

	require.NoError(t, bridge.GrantPluginPermissions("demo_plugin", []string{"terminal", "network"}, "webadmin"))
	list := bridge.ExternalPlugins()
	require.Len(t, list, 1)
	p := list[0]
	assert.Equal(t, "demo_plugin", p.Name)
	assert.Equal(t, "plugin", p.Kind)
	assert.Equal(t, PluginPermissionStatusGranted, p.Status)
	assert.ElementsMatch(t, []string{"terminal", "network"}, p.GrantedPermissions)
	assert.Equal(t, "webadmin", p.ApprovedBy)
	assert.False(t, p.Loaded)
	assert.NotNil(t, p.RequestedPermissions)
	assert.NotNil(t, p.MissingPermissions)

	require.NoError(t, bridge.RevokePluginPermissions("demo_plugin", []string{"terminal"}, "webadmin"))
	list = bridge.ExternalPlugins()
	require.Len(t, list, 1)
	assert.Equal(t, PluginPermissionStatusGranted, list[0].Status)
	assert.Equal(t, []string{"network"}, list[0].GrantedPermissions)

	require.NoError(t, bridge.RevokePluginPermissions("demo_plugin", nil, "webadmin"))
	list = bridge.ExternalPlugins()
	require.Len(t, list, 1)
	assert.Equal(t, PluginPermissionStatusDenied, list[0].Status)
	assert.Empty(t, list[0].GrantedPermissions)

	require.NoError(t, bridge.ReloadExternalPlugins())
}
