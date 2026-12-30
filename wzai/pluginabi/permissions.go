package pluginabi

import "strings"

// Permission names declared by external plugins in plugin.register.
//
// Basic permissions are informational: older plugins that declare no
// permissions at all keep working with the same non-sensitive host API
// (events/log/reply/send/getConfig/getPluginConfig/getService/screenshot/api/
// runtimeInfo).
//
// Sensitive permissions must be explicitly approved by wzai before they take
// effect. A plugin that declares a sensitive permission which has not been
// granted is put into a permission-pending state and is not loaded/started.
const (
	// Basic / non-sensitive capabilities.
	PermissionEvents      = "events"
	PermissionSendMessage = "send_message"
	PermissionLog         = "log"
	PermissionConfig      = "config"
	PermissionService     = "service"
	PermissionAdapter     = "adapter"

	// Sensitive capabilities (require explicit approval).
	PermissionTerminal   = "terminal"
	PermissionNetwork    = "network"
	PermissionFilesystem = "filesystem"
)

// SensitivePermissions lists all permissions that require an explicit grant.
var SensitivePermissions = []string{
	PermissionTerminal,
	PermissionNetwork,
	PermissionFilesystem,
}

// AllPermissions lists every permission currently understood by the host.
var AllPermissions = []string{
	PermissionEvents,
	PermissionSendMessage,
	PermissionLog,
	PermissionConfig,
	PermissionService,
	PermissionAdapter,
	PermissionTerminal,
	PermissionNetwork,
	PermissionFilesystem,
}

// NormalizePermission canonicalizes a permission name.
func NormalizePermission(p string) string {
	return strings.ToLower(strings.TrimSpace(p))
}

// IsSensitivePermission reports whether p requires explicit wzai approval.
func IsSensitivePermission(p string) bool {
	switch NormalizePermission(p) {
	case PermissionTerminal, PermissionNetwork, PermissionFilesystem:
		return true
	}
	return false
}

// IsKnownPermission reports whether p is one of the protocol permissions.
func IsKnownPermission(p string) bool {
	switch NormalizePermission(p) {
	case PermissionEvents, PermissionSendMessage, PermissionLog,
		PermissionConfig, PermissionService, PermissionAdapter,
		PermissionTerminal, PermissionNetwork, PermissionFilesystem:
		return true
	}
	return false
}

// NormalizePermissions deduplicates and canonicalizes a permission list while
// preserving the original order.
func NormalizePermissions(perms []string) []string {
	out := make([]string, 0, len(perms))
	seen := make(map[string]bool, len(perms))
	for _, raw := range perms {
		p := NormalizePermission(raw)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}
