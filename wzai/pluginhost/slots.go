package pluginhost

import "sync"

// host slots: each loaded plugin gets a numeric slot so the C trampoline can
// find the right Handle without cgo callbacks.

var (
	hostSlots   = map[uint64]*Handle{}
	nextSlot    uint64
	hostSlotsMu sync.Mutex
)

func newHostSlot(h *Handle) uint64 {
	hostSlotsMu.Lock()
	defer hostSlotsMu.Unlock()
	nextSlot++
	hostSlots[nextSlot] = h
	return nextSlot
}

func freeHostSlot(slot uint64) {
	hostSlotsMu.Lock()
	defer hostSlotsMu.Unlock()
	delete(hostSlots, slot)
}

// The C-callable trampoline. Go function pointers cannot be passed to C
// without cgo, so we expose a syscall-based bridge: the plugin is given the
// address of a tiny native stub that calls back into Go via a syscall gate.
//
// Practical approach used here: we hand the plugin the address of
// runtime-provided assembly? Not available without cgo. Instead we compile a
// minimal C trampoline at build time via -tags; when cgo is unavailable
// (Windows without gcc), the host bridge falls back to a polling mechanism:
// plugins built against wzai SDK call host calls through the SAME
// wzai_plugin_call entry with method "host.call", making the trampoline
// unnecessary. The slot field still disambiguates plugins.
func hostBridgeTrampoline() uintptr {
	return hostBridgeAddr()
}

// hostBridgeAddr resolves the native stub address.
// Implementation notes:
//   - With cgo builds, hostBridgeAddr is provided by bridge_cgo.go.
//   - Without cgo, we synthesize the address of a Go assembly trampoline
//     defined in bridge_asm.s (available on windows/amd64 and linux/amd64).
var hostBridgeImpl uintptr

func hostBridgeAddr() uintptr { return hostBridgeImpl }
