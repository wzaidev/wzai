package pluginhost

import (
	"encoding/json"
)

// InMemoryPlugin is a test-double that satisfies the external-plugin ABI
// without loading a native library. Used by tests and by the example bot
// when built without CGO.
type InMemoryPlugin struct {
	// Info optionally describes the in-memory plugin (name/permissions).
	Info PluginInfo
	info PluginInfo
	// Handle is called for each plugin->host or host->plugin call.
	Handle func(method string, payload json.RawMessage) (json.RawMessage, error)
}

// NewInMemory returns a Handle whose callPlugin delegates to the InMemoryPlugin.
// It lets us exercise the full JSON-RPC round-trip (register/setup/dispatch)
// without a native compiler on the host.
func NewInMemory(imp *InMemoryPlugin) *Handle {
	info := imp.info
	if info.Name == "" && info.Kind == "" && len(info.Permissions) == 0 {
		info = imp.Info
	}
	refs := 1
	if info.Kind == KindBundle {
		refs = 0
	}
	h := &Handle{info: info, sandbox: defaultSandboxConfig(), refs: refs}
	h.setDeclaredPermissions(info.Permissions)
	// Register a host slot just like Host.Load does, so in-memory plugins can
	// use the same host.call bridge as native ones.
	h.hostSlot = newHostSlot(h)
	h.callPluginFn = func(method, payload string) (string, error) {
		res, err := imp.Handle(method, json.RawMessage(payload))
		if err != nil {
			return "", err
		}
		return string(res), nil
	}
	return h
}
