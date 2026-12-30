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
	// MethodPluginPoll drains async plugin -> host traffic for ordinary
	// external plugins (kind != adapter/bundle). Payload is empty or
	// {} / {"responses":[...]} where responses acknowledges earlier host
	// calls returned in a "host" array and carrying a non-empty id. The
	// response uses the standard envelope:
	// {"result": ..., "host": [{"id":"...","method":"host.log","payload":{...}}]}
	// Old plugins may return an "unsupported"/"unknown method" error; the
	// host then stops polling quietly.
	MethodPluginPoll = "plugin.poll"

	// Host -> plugin event delivery
	MethodEventDispatch = "event.dispatch"

	// Plugin -> host calls
	MethodHostReply           = "host.reply"
	MethodHostSend            = "host.send"
	MethodHostLog             = "host.log"
	MethodHostGetConfig       = "host.getConfig"
	MethodHostGetPluginConfig = "host.getPluginConfig"
	MethodHostGetService      = "host.getService"
	// MethodHostScreenshot renders HTML to PNG/JPEG and returns the image
	// bytes as base64 (basic capability, associated with service).
	MethodHostScreenshot = "host.screenshot"
	// MethodHostAPI invokes a raw adapter bot action (basic capability,
	// associated with send_message/events).
	MethodHostAPI = "host.api"
	// MethodHostRuntimeInfo returns non-sensitive runtime metadata (basic).
	MethodHostRuntimeInfo = "host.runtimeInfo"

	// Sensitive host capabilities. These are only served when the handle has
	// been explicitly granted the matching permission.
	MethodHostExec      = "host.exec"
	MethodHostTerminal  = "host.terminal" // alias of host.exec
	MethodHostHTTP      = "host.http"
	MethodHostNetwork   = "host.network" // alias of host.http
	MethodHostReadFile  = "host.readFile"
	MethodHostWriteFile = "host.writeFile"
	MethodHostFS        = "host.fs" // {"op":"read"|"write", ...}
	// MethodHostCall is the no-cgo fallback bridge for plugin -> host calls.
	// Payload: {"slot":N,"id":"...","method":"host.log","payload":{...}}.
	// The host routes it to the onCall handler registered for slot and returns
	// an RPCResponse JSON document.
	MethodHostCall = "host.call"

	// External adapter protocol (host -> plugin)
	MethodAdapterValidate  = "adapter.validate"  // payload: config map; error response = invalid
	MethodAdapterStart     = "adapter.start"     // payload: config map
	MethodAdapterStop      = "adapter.stop"      // payload: {"reason": "..."}
	MethodAdapterInstances = "adapter.instances" // response: array of instance info
	MethodAdapterSend      = "adapter.send"      // payload: {bot_id, target, message}
	MethodAdapterAPI       = "adapter.api"       // payload: {bot_id, action, params}
	// MethodAdapterPoll drains async plugin -> host calls. Payload is empty or
	// {}. The response uses the standard envelope:
	// {"host":[{"id":"...","method":"adapter.emit","payload":{...}}, ...], "result":...}
	// where each host entry is produced by background adapter threads
	// (bot_connected / bot_disconnected / event / log). Old plugins may return
	// an "unsupported"/"unknown method" error; the host then stops polling.
	MethodAdapterPoll = "adapter.poll"

	// External adapter protocol (plugin -> host)
	MethodAdapterEmit = "adapter.emit" // payload: {action: bot_connected|bot_disconnected|event|log, ...}

	// Bundle protocol (host -> bundle plugin).
	// A bundle library exposes multiple logical adapters from one shared
	// Go runtime / dynamic library. Every adapter-scoped call is forwarded
	// through this single method. Payload:
	// {"adapter":"<name>","method":"adapter.start","payload":"<original payload>"}
	// The plugin dispatches to the named sub-adapter and returns that
	// sub-adapter's raw response envelope unchanged ({result,host,error}).
	MethodBundleDispatch = "bundle.dispatch"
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

// HostCallRequest is the payload of the plugin -> host "host.call" method.
// The slot identifies which loaded plugin handle is calling back; method and
// payload are the actual host method (e.g. host.log / adapter.emit) to serve.
type HostCallRequest struct {
	Slot    uint64          `json:"slot"`
	ID      string          `json:"id,omitempty"`
	Method  string          `json:"method"`
	Payload json.RawMessage `json:"payload,omitempty"`
}
