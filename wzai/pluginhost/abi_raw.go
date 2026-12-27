package pluginhost

// Raw C ABI structs shared by all loaders.

// pluginAPIRaw mirrors the plugin-side WzaiPluginAPI struct returned by
// wzai_plugin_init: { u64 abi; call_fn; shutdown_fn; }
type pluginAPIRaw struct {
	abi    uint64
	callFn uintptr
	shutFn uintptr
}

// hostAPIRaw is the struct handed to wzai_plugin_init:
// { u64 abi; call_fn; u64 slot; }
// callFn points at a native trampoline on cgo builds; 0 means the plugin must
// route host calls through its own call entry with method "host.call" and
// payload {"slot":N,"method":"...","payload":{...}} (no-cgo builds).
type hostAPIRaw struct {
	abi    uint64
	callFn uintptr
	slot   uint64
}
