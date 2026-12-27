//go:build windows && amd64 && !cgo

package pluginhost

// hostBridgeAsm: see poll_bridge.go — on Windows without cgo we don't pass a
// native trampoline; plugins invoke host methods via wzai_plugin_call with
// method "host.call" and payload {slot, method, payload} (self-call bridge).
func hostBridgeInit() {
	hostBridgeImpl = 0
}
