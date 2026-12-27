// Package pluginabi defines the native C ABI + JSON-RPC contract used to load
// external wzai plugins compiled as shared libraries (.dll/.so/.dylib),
// modeled after CLIProxyAPI's sdk/pluginabi.
package pluginabi

import "encoding/json"

// ABI negotiation versions.
const (
	ABIVersion    = 1
	SchemaVersion = 1
)

// JSON-RPC method names.
const (
	MethodPluginRegister = "plugin.register"
	MethodPluginSetup    = "plugin.setup"
	MethodPluginShutdown = "plugin.shutdown"

	// Host -> plugin event delivery
	MethodEventDispatch = "event.dispatch"

	// Plugin -> host calls
	MethodHostReply           = "host.reply"
	MethodHostSend            = "host.send"
	MethodHostLog             = "host.log"
	MethodHostGetConfig       = "host.getConfig"
	MethodHostGetPluginConfig = "host.getPluginConfig"
	MethodHostGetService      = "host.getService"

	// External adapter protocol (host -> plugin)
	MethodAdapterValidate  = "adapter.validate"  // payload: config map; error response = invalid
	MethodAdapterStart     = "adapter.start"     // payload: config map
	MethodAdapterStop      = "adapter.stop"      // payload: {"reason": "..."}
	MethodAdapterInstances = "adapter.instances" // response: array of instance info
	MethodAdapterSend      = "adapter.send"      // payload: {bot_id, target, message}
	MethodAdapterAPI       = "adapter.api"       // payload: {bot_id, action, params}

	// External adapter protocol (plugin -> host)
	MethodAdapterEmit = "adapter.emit" // payload: {action: bot_connected|bot_disconnected|event|log, ...}
)

// RPCRequest is a JSON-RPC-ish request envelope.
type RPCRequest struct {
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// RPCResponse is the reply envelope.
type RPCResponse struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}
