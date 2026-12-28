package webui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeExternalBridge struct {
	plugins       map[string]*ExternalPluginInfo
	reloadCalls   int
	grantCalls    int
	revokeCalls   int
	lastActor     string
	lastPerms     []string
	reloadFailure error
}

func newFakeExternalBridge() *fakeExternalBridge {
	return &fakeExternalBridge{plugins: map[string]*ExternalPluginInfo{
		"echo": {
			Name:                 "echo",
			Kind:                 "plugin",
			Version:              "1.0.0",
			Path:                 "/plugins/echo.dll",
			Status:               "pending",
			RequestedPermissions: []string{"events", "network", "terminal"},
			GrantedPermissions:   []string{},
			MissingPermissions:   []string{"terminal", "network"},
			Loaded:               false,
		},
		"ext_adapter": {
			Name:                 "ext_adapter",
			Kind:                 "adapter",
			Version:              "2.0.0",
			Path:                 "/plugins/ext_adapter.dll",
			Status:               "granted",
			RequestedPermissions: []string{"adapter", "network"},
			GrantedPermissions:   []string{"network"},
			MissingPermissions:   []string{},
			Loaded:               true,
		},
	}}
}

func (f *fakeExternalBridge) bridge() *RuntimeBridge {
	return &RuntimeBridge{
		ExternalPlugins: func() []ExternalPluginInfo {
			out := make([]ExternalPluginInfo, 0, len(f.plugins))
			for _, p := range f.plugins {
				cp := *p
				cp.RequestedPermissions = append([]string{}, p.RequestedPermissions...)
				cp.GrantedPermissions = append([]string{}, p.GrantedPermissions...)
				cp.MissingPermissions = append([]string{}, p.MissingPermissions...)
				out = append(out, cp)
			}
			return out
		},
		GrantPluginPermissions: func(name string, perms []string, actor string) error {
			f.grantCalls++
			f.lastActor = actor
			f.lastPerms = append([]string{}, perms...)
			p, ok := f.plugins[name]
			if !ok {
				return assert.AnError
			}
			merged := map[string]bool{}
			for _, perm := range append(append([]string{}, p.GrantedPermissions...), perms...) {
				merged[perm] = true
			}
			p.GrantedPermissions = nil
			for _, perm := range []string{"filesystem", "network", "terminal"} {
				if merged[perm] {
					p.GrantedPermissions = append(p.GrantedPermissions, perm)
				}
			}
			var missing []string
			for _, perm := range p.MissingPermissions {
				if !merged[perm] {
					missing = append(missing, perm)
				}
			}
			p.MissingPermissions = missing
			if len(missing) == 0 {
				p.Status = "granted"
			}
			return nil
		},
		RevokePluginPermissions: func(name string, perms []string, actor string) error {
			f.revokeCalls++
			f.lastActor = actor
			f.lastPerms = append([]string{}, perms...)
			p, ok := f.plugins[name]
			if !ok {
				return assert.AnError
			}
			if len(perms) == 0 {
				p.GrantedPermissions = []string{}
			} else {
				remove := map[string]bool{}
				for _, perm := range perms {
					remove[perm] = true
				}
				var kept []string
				for _, perm := range p.GrantedPermissions {
					if !remove[perm] {
						kept = append(kept, perm)
					}
				}
				p.GrantedPermissions = kept
			}
			p.Status = "denied"
			return nil
		},
		ReloadExternalPlugins: func() error {
			f.reloadCalls++
			return f.reloadFailure
		},
	}
}

func TestExternalPluginsListAndGrantRevokeFlow(t *testing.T) {
	e := newDBTestEnv(t)
	fake := newFakeExternalBridge()
	e.svc.Bridge = fake.bridge()

	// list
	code, env := callAPI(t, e.h, "GET", "/api/plugins/external", e.token, nil)
	require.Equal(t, 200, code, "%+v", env)
	list := dataList(t, env)
	require.Len(t, list, 2)
	byName := map[string]map[string]any{}
	for _, row := range list {
		byName[row["name"].(string)] = row
	}
	echo := byName["echo"]
	require.NotNil(t, echo)
	assert.Equal(t, "plugin", echo["kind"])
	assert.Equal(t, "pending", echo["status"])
	assert.Equal(t, false, echo["loaded"])
	assert.Equal(t, []any{"events", "network", "terminal"}, echo["requested_permissions"])
	assert.Equal(t, []any{}, echo["granted_permissions"])
	assert.Equal(t, []any{"terminal", "network"}, echo["missing_permissions"])
	assert.Equal(t, "1.0.0", echo["version"])
	assert.Equal(t, "/plugins/echo.dll", echo["path"])
	_, hasError := echo["error"]
	assert.True(t, hasError, "error field should always be present")
	adapter := byName["ext_adapter"]
	require.NotNil(t, adapter)
	assert.Equal(t, "adapter", adapter["kind"])
	assert.Equal(t, true, adapter["loaded"])

	// unknown plugin -> 404
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/missing/permissions/grant", e.token, map[string]any{"permissions": []string{"network"}})
	assert.Equal(t, 404, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/missing/permissions/revoke", e.token, map[string]any{"permissions": []string{"network"}})
	assert.Equal(t, 404, code)

	// unknown permission -> 400 / empty permission list -> 400 / bad JSON -> 400
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/grant", e.token, map[string]any{"permissions": []string{"root"}})
	assert.Equal(t, 400, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/grant", e.token, map[string]any{"permissions": []string{}})
	assert.Equal(t, 400, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/revoke", e.token, map[string]any{"permissions": []string{"bogus"}})
	assert.Equal(t, 400, code)

	// grant sensitive perms as root -> persisted, reload called, state updated
	code, env = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/grant", e.token, map[string]any{"permissions": []string{"network", "terminal"}})
	require.Equal(t, 200, code, "grant: %s", string(env.Data))
	granted := dataMap(t, env)
	assert.Equal(t, "granted", granted["status"])
	assert.ElementsMatch(t, []any{"network", "terminal"}, granted["granted_permissions"])
	assert.Equal(t, []any{}, granted["missing_permissions"])
	assert.Equal(t, 1, fake.grantCalls)
	assert.Equal(t, 1, fake.reloadCalls)
	assert.Equal(t, "root", fake.lastActor)
	assert.ElementsMatch(t, []string{"network", "terminal"}, fake.lastPerms)

	// grant response should carry the updated list state
	code, env = callAPI(t, e.h, "GET", "/api/plugins/external", e.token, nil)
	require.Equal(t, 200, code)
	require.Contains(t, string(env.Data), `"status":"granted"`)

	// revoke on a loaded plugin -> reload_required hint
	code, env = callAPI(t, e.h, "POST", "/api/plugins/external/ext_adapter/permissions/revoke", e.token, map[string]any{"permissions": []string{"network"}})
	require.Equal(t, 200, code, "revoke: %s", string(env.Data))
	revoked := dataMap(t, env)
	assert.Equal(t, "denied", revoked["status"])
	assert.Equal(t, true, revoked["reload_required"])
	assert.NotEmpty(t, revoked["message"])
	assert.Equal(t, 1, fake.revokeCalls)
	assert.Equal(t, "root", fake.lastActor)

	// reload endpoint returns the state list
	beforeReloads := fake.reloadCalls
	code, env = callAPI(t, e.h, "POST", "/api/plugins/external/reload", e.token, nil)
	require.Equal(t, 200, code, "%+v", env)
	assert.Len(t, dataList(t, env), 2)
	assert.Equal(t, beforeReloads+1, fake.reloadCalls)

	// audit trail: grant + revoke + reload recorded with actor root
	code, env = callAPI(t, e.h, "GET", "/api/audit-logs?action=plugin.permission.grant", e.token, nil)
	require.Equal(t, 200, code, "%+v", env)
	rows := dataList(t, env)
	require.NotEmpty(t, rows)
	assert.Equal(t, "external_plugin", rows[0]["target_type"])
	assert.Equal(t, "echo", rows[0]["target_id"])
	assert.Equal(t, "root", rows[0]["actor"])
	var detail map[string]any
	require.NoError(t, json.Unmarshal([]byte(rows[0]["detail"].(string)), &detail))
	assert.ElementsMatch(t, []any{"network", "terminal"}, detail["permissions"])

	code, env = callAPI(t, e.h, "GET", "/api/audit-logs?action=plugin.permission.revoke", e.token, nil)
	require.Equal(t, 200, code)
	rows = dataList(t, env)
	require.NotEmpty(t, rows)
	assert.Equal(t, "ext_adapter", rows[0]["target_id"])
}

func TestExternalPluginsPermissionChecks(t *testing.T) {
	e := newDBTestEnv(t)
	fake := newFakeExternalBridge()
	e.svc.Bridge = fake.bridge()

	// viewer without plugins permission: list denied 403
	e.createUser(t, "viewer1", "viewer-pw", "viewer")
	viewerTok := e.login(t, "viewer1", "viewer-pw")
	code, _ := callAPI(t, e.h, "GET", "/api/plugins/external", viewerTok, nil)
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/grant", viewerTok, map[string]any{"permissions": []string{"network"}})
	assert.Equal(t, 403, code)

	// op has plugins permission but not admin: can list, cannot grant sensitive
	e.createUser(t, "op1", "op-pw", "op")
	opTok := e.login(t, "op1", "op-pw")
	code, env := callAPI(t, e.h, "GET", "/api/plugins/external", opTok, nil)
	require.Equal(t, 200, code, "%+v", env)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/grant", opTok, map[string]any{"permissions": []string{"network"}})
	assert.Equal(t, 403, code)
	assert.Equal(t, 0, fake.grantCalls)
	// revoke is a plugin-management action, allowed for op
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/ext_adapter/permissions/revoke", opTok, map[string]any{"permissions": []string{"network"}})
	assert.Equal(t, 200, code)
	assert.Equal(t, "op1", fake.lastActor)

	// unauthenticated -> 401
	code, _ = callAPI(t, e.h, "GET", "/api/plugins/external", "", nil)
	assert.Equal(t, 401, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/grant", "", map[string]any{"permissions": []string{"network"}})
	assert.Equal(t, 401, code)

	// root works; non-root with admin+plugins group also works
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/grant", e.token, map[string]any{"permissions": []string{"network"}})
	assert.Equal(t, 200, code)
	_, err := e.svc.accounts.UpsertGroup("pluginadmin", []string{"overview", "plugins", "admin"}, false)
	require.NoError(t, err)
	e.createUser(t, "padmin", "padmin-pw", "pluginadmin")
	adminTok := e.login(t, "padmin", "padmin-pw")
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/grant", adminTok, map[string]any{"permissions": []string{"terminal"}})
	assert.Equal(t, 200, code)
	assert.Equal(t, "padmin", fake.lastActor)
}

func TestExternalPluginsUnavailableWithoutBridge(t *testing.T) {
	e := newDBTestEnv(t)
	code, env := callAPI(t, e.h, "GET", "/api/plugins/external", e.token, nil)
	require.Equal(t, 200, code)
	assert.Empty(t, dataList(t, env))
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/reload", e.token, nil)
	assert.Equal(t, 500, code)
	code, _ = callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/grant", e.token, map[string]any{"permissions": []string{"network"}})
	assert.Equal(t, 500, code)
}

func TestExternalPluginsRevokeWithoutLoadedHint(t *testing.T) {
	e := newDBTestEnv(t)
	fake := newFakeExternalBridge()
	e.svc.Bridge = fake.bridge()
	code, env := callAPI(t, e.h, "POST", "/api/plugins/external/echo/permissions/revoke", e.token, nil)
	require.Equal(t, 200, code, "revoke: %s", string(env.Data))
	st := dataMap(t, env)
	assert.Equal(t, "denied", st["status"])
	_, hasHint := st["reload_required"]
	assert.False(t, hasHint, "unloaded plugin revoke should not ask for reload")
	assert.Equal(t, 1, fake.revokeCalls)
	assert.Empty(t, fake.lastPerms, "empty body should revoke all permissions")
	assert.True(t, strings.Contains(string(env.Data), `"granted_permissions":[]`))
}
