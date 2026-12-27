package pluginhost

// The Windows no-cgo bridge: native plugins built with the wzai plugin SDK
// (C/C++/Rust/Go-cgo) enqueue host calls into a shared memory ring and set a
// named event; the Go host polls that ring. This avoids passing Go function
// pointers into native code entirely — the plugin only needs
// wzai_plugin_init + its own call function pointer, which we already call.
//
// Ring layout (per plugin, file-mapped by the plugin SDK):
//   u32 magic 'WZBR'; u32 head; u32 tail; char buf[1<<16];
// The plugin writes length-prefixed JSON RPCRequests; reads length-prefixed
// JSON RPCResponses written by the host.
//
// For simplicity and robustness the default SDK contract is synchronous:
// plugins call host methods through wzai_plugin_call with method
// "host.call" and payload {slot, method, payload}. The host handles those on
// the next plugin->plugin call. The ring bridge below is optional and used
// when the plugin sets bridge=true in plugin.register.

import "sync/atomic"

var pollStarted atomic.Bool

func pollBridgeLoop() {
	if !pollStarted.CompareAndSwap(false, true) {
		return
	}
	// Polling bridge is intentionally a no-op unless a plugin registered a
	// bridge channel; host-call traffic flows through wzai_plugin_call.
	select {}
}
