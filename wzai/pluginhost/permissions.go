package pluginhost

import (
	"fmt"
	"sort"

	"github.com/wzai/wzai/pluginabi"
)

// Permission helpers attached to a Handle. The loader (wzai root package)
// computes which sensitive permissions have been granted from the persistent
// permission store and pushes them onto the handle before plugin.setup /
// adapter.start. The host call layer (builtinHostResponse) enforces them on
// every plugin -> host request path, including batched "host" arrays and the
// "host.call" fallback.

func permissionSet(perms []string) map[string]bool {
	out := make(map[string]bool, len(perms))
	for _, raw := range pluginabi.NormalizePermissions(perms) {
		out[pluginabi.NormalizePermission(raw)] = true
	}
	return out
}

func (x *Handle) setDeclaredPermissions(perms []string) {
	set := permissionSet(perms)
	x.mu.Lock()
	x.declaredPerms = set
	x.mu.Unlock()
}

// SetPermissions sets the plugin's declared permissions and the capabilities
// explicitly granted by wzai. Basic capabilities stay available regardless.
func (x *Handle) SetPermissions(declared, granted []string) {
	if x == nil {
		return
	}
	x.mu.Lock()
	x.declaredPerms = permissionSet(declared)
	x.grantedPerms = permissionSet(granted)
	x.mu.Unlock()
}

// SetGrantedPermissions replaces the explicitly granted capability set.
func (x *Handle) SetGrantedPermissions(perms []string) {
	if x == nil {
		return
	}
	x.mu.Lock()
	x.grantedPerms = permissionSet(perms)
	x.mu.Unlock()
}

// DeclaredPermissions returns a sorted copy of the declared permissions.
func (x *Handle) DeclaredPermissions() []string {
	if x == nil {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return sortedKeys(x.declaredPerms)
}

// GrantedPermissions returns a sorted copy of the explicitly granted
// permissions.
func (x *Handle) GrantedPermissions() []string {
	if x == nil {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return sortedKeys(x.grantedPerms)
}

// HasPermission reports whether the handle may use the named capability.
// Sensitive capabilities require an explicit grant; basic capabilities are
// always available for backward compatibility with legacy plugins.
func (x *Handle) HasPermission(perm string) bool {
	p := pluginabi.NormalizePermission(perm)
	if !pluginabi.IsSensitivePermission(p) {
		return pluginabi.IsKnownPermission(p)
	}
	if x == nil {
		return false
	}
	x.mu.Lock()
	ok := x.grantedPerms[p]
	x.mu.Unlock()
	return ok
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// permissionDenied builds the standardized denial response.
func permissionDenied(id, perm string) (pluginabi.RPCResponse, bool) {
	return pluginabi.RPCResponse{
		ID:    id,
		Error: "permission denied: " + pluginabi.NormalizePermission(perm),
	}, true
}

// builtinHostResponse serves the permission-gated built-in host methods and
// returns handled=false for any other method (which is then forwarded to the
// registered onCall handler).
func (x *Handle) builtinHostResponse(req pluginabi.RPCRequest) (pluginabi.RPCResponse, bool) {
	switch req.Method {
	case pluginabi.MethodHostExec, pluginabi.MethodHostTerminal:
		if !x.HasPermission(pluginabi.PermissionTerminal) {
			return permissionDenied(req.ID, pluginabi.PermissionTerminal)
		}
		return x.handleHostExec(req), true
	case pluginabi.MethodHostHTTP, pluginabi.MethodHostNetwork:
		if !x.HasPermission(pluginabi.PermissionNetwork) {
			return permissionDenied(req.ID, pluginabi.PermissionNetwork)
		}
		return x.handleHostHTTP(req), true
	case pluginabi.MethodHostReadFile, pluginabi.MethodHostWriteFile, pluginabi.MethodHostFS:
		if !x.HasPermission(pluginabi.PermissionFilesystem) {
			return permissionDenied(req.ID, pluginabi.PermissionFilesystem)
		}
		return x.handleHostFS(req), true
	}
	return pluginabi.RPCResponse{}, false
}

// requirePermission is exported for hosts that serve their own sensitive
// methods and want consistent denial semantics.
func (x *Handle) RequirePermission(id, perm string) error {
	if x.HasPermission(perm) {
		return nil
	}
	return fmt.Errorf("permission denied: %s", pluginabi.NormalizePermission(perm))
}
