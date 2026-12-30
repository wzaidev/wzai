// Package pluginhost loads external native plugins (.dll/.so/.dylib) that
// export the wzai C ABI and speak the pluginabi JSON-RPC protocol.
package pluginhost

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/wzai/wzai/pluginabi"
)

// IsPluginFile reports whether a filename looks like a loadable plugin.
func IsPluginFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".dll", ".so", ".dylib":
		return true
	}
	return false
}

// Plugin kinds accepted in plugin.register.
const (
	KindPlugin  = "plugin"
	KindAdapter = "adapter"
	// KindBundle is a single native library that hosts multiple logical
	// adapters sharing one runtime. The host registers each adapter listed in
	// PluginInfo.Adapters independently.
	KindBundle = "bundle"
)

// BundleAdapterInfo describes one logical adapter exposed by a KindBundle
// library. Every adapter gets its own logical Handle, permissions, schema and
// lifecycle while sharing the underlying native library.
type BundleAdapterInfo struct {
	Name        string          `json:"name"`
	Version     string          `json:"version,omitempty"`
	Description string          `json:"description,omitempty"`
	Permissions []string        `json:"permissions,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	License     string          `json:"license,omitempty"`
	Tags        []string        `json:"tags,omitempty"`
}

// PluginInfo is what a plugin declares at register time.
type PluginInfo struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description"`
	Events      []string `json:"events"` // route patterns it wants (informational)
	// Kind is "adapter" for external protocol adapters, "bundle" for a
	// multi-adapter library, or empty for a regular plugin.
	Kind string `json:"kind,omitempty"`
	// Schema is the adapter config schema (json object) when Kind == "adapter".
	Schema json.RawMessage `json:"schema,omitempty"`
	// Permissions declares the capabilities the plugin intends to use.
	// Empty means a legacy plugin: basic non-sensitive host APIs stay
	// available, sensitive capabilities (terminal/network/filesystem) are
	// denied by default until explicitly granted by wzai.
	Permissions []string `json:"permissions,omitempty"`
	// Priority is the plugin's preferred event-dispatch priority (lower runs
	// earlier). External config `external.<name>.priority` overrides it when
	// non-zero. Zero falls back to the framework default (100).
	Priority int `json:"priority,omitempty"`
	// Adapters lists the logical adapters exposed when Kind == "bundle".
	Adapters []BundleAdapterInfo `json:"adapters,omitempty"`
}

// validateBundleAdapters checks that every bundle adapter has a legal, unique
// name. Invalid declarations are rejected at register time rather than
// producing half-registered adapters or crashing later.
func validateBundleAdapters(adapters []BundleAdapterInfo) error {
	if len(adapters) == 0 {
		return fmt.Errorf("bundle declares no adapters")
	}
	seen := make(map[string]bool, len(adapters))
	for i := range adapters {
		a := &adapters[i]
		if a.Name == "" {
			return fmt.Errorf("bundle adapter #%d has empty name", i)
		}
		if strings.TrimSpace(a.Name) != a.Name {
			return fmt.Errorf("bundle adapter name %q has surrounding whitespace", a.Name)
		}
		for _, r := range a.Name {
			if unicode.IsSpace(r) || unicode.IsControl(r) || r == '/' || r == '\\' {
				return fmt.Errorf("bundle adapter name %q contains illegal character %q", a.Name, r)
			}
		}
		if seen[a.Name] {
			return fmt.Errorf("duplicate bundle adapter name %q", a.Name)
		}
		seen[a.Name] = true
	}
	return nil
}

// HostCallHandler serves plugin -> host requests.
type HostCallHandler func(req pluginabi.RPCRequest) pluginabi.RPCResponse

// Handle is a live connection to a loaded native plugin.
type Handle struct {
	mu             sync.Mutex
	path           string
	lib            *nativeLib
	api            *pluginAPIRaw
	info           PluginInfo
	onCall         HostCallHandler
	callResultSink func(req pluginabi.RPCRequest, resp pluginabi.RPCResponse)
	closed         atomic.Bool
	logger         *slog.Logger
	nextID         atomic.Uint64
	hostSlot       uint64
	callPluginFn   func(method, payload string) (string, error) // in-memory override

	// Permission state. Basic (non-sensitive) capabilities remain available
	// for backward compatibility; sensitive capabilities require the matching
	// entry in grantedPerms (set by the loader after wzai approval).
	declaredPerms map[string]bool
	grantedPerms  map[string]bool
	sandbox       SandboxConfig

	// shutdownOnce / unloadOnce make plugin.shutdown and Unload exactly-once.
	shutdownOnce sync.Once
	unloadOnce   sync.Once

	// Bundle support. A bundle root owns the native library and shares it
	// with derived logical adapter handles. parent is non-nil only on derived
	// handles. nativeMu serializes every native call entering the shared
	// library (bundle adapters must never enter it concurrently).
	nativeMu      sync.Mutex
	parent        *Handle
	adapterName   string  // derived handle: adapter name inside the bundle
	activeDerived *Handle // root: adapter whose native call is in flight
	refs          int     // root: root ownership + live derived handles
	derived       map[string]*Handle
	physOnce      sync.Once
}

// Host manages all loaded external plugins.
type Host struct {
	mu     sync.Mutex
	loaded map[string]*Handle // by path
	logger *slog.Logger
}

func New(logger *slog.Logger) *Host {
	if logger == nil {
		logger = slog.Default()
	}
	return &Host{loaded: map[string]*Handle{}, logger: logger}
}

// host call trampoline registry kept for cgo builds; no-cgo builds route
// host calls through the plugin's own call entry ("host.call" method).
var (
	hostRegistryMu sync.Mutex
)

// 装载器接缝：打开动态库与 ABI 握手两步。
//
// 真实装载需要原生动态库，而 race 构建下不能把 Go c-shared 插件装进测试进程，
// 于是「版本错位被拒绝」「失败不被登记」这类装载期不变式没法直接驱动 Load 覆盖。
// 把这两步提成可替换的函数变量后，测试可以注入假实现；默认值就是原来的实现，
// 因此生产行为完全不变。
var (
	openPluginLib = func(path string) (*nativeLib, error) { return dlopen(path) }
	handshakeABI  = func(lib *nativeLib, hostAPI *hostAPIRaw) (*pluginAPIRaw, error) {
		return lib.callInit(hostAPI)
	}
)

// Load opens the library and performs the ABI handshake.
func (h *Host) Load(path string) (*Handle, error) {
	h.mu.Lock()
	if _, dup := h.loaded[path]; dup {
		h.mu.Unlock()
		return nil, fmt.Errorf("plugin already loaded: %s", path)
	}
	h.mu.Unlock()

	lib, err := openPluginLib(path)
	if err != nil {
		return nil, err
	}
	handle := &Handle{path: path, lib: lib, logger: h.logger, sandbox: defaultSandboxConfig(), refs: 1}

	// The host API we hand to the plugin. Function pointers can't cross
	// the C boundary directly from Go without cgo callbacks, so we use a
	// pre-allocated trampoline assembled in asm-free fashion: the plugin
	// calls our exported stub `wzai_host_call_bridge`, and we resolve the
	// handle via a per-plugin slot id encoded in the method string.
	// Simpler and ABI-safe: plugins get their host calls answered by
	// calling the exported C stub with (slot_id, method, payload).
	slot := newHostSlot(handle)
	handle.hostSlot = slot
	// 握手或校验失败时必须回收 slot：否则每次失败的装载都会在全局 hostSlots
	// 里留下一条永不回收的记录（还会连带留住 Handle 及其持有的资源）。
	registered := false
	defer func() {
		if !registered {
			freeHostSlot(slot)
		}
	}()

	hostAPI := &hostAPIRaw{abi: pluginabi.ABIVersion, callFn: hostBridgeTrampoline(), slot: slot}
	api, err := handshakeABI(lib, hostAPI)
	if err != nil {
		lib.close()
		return nil, err
	}
	// 校验插件声明的 ABI 版本。
	//
	// 以前这里**从来不比对**：版本错位的插件会被直接加载，
	// 之后表现为难以定位的崩溃或数据错乱，而不是一句明确的
	// 「ABI 版本不兼容」。ABI 结构体布局变了，旧插件直接无法工作，
	// 必须在装载时就拦下来。
	if api == nil {
		lib.close()
		return nil, fmt.Errorf("插件 %s 初始化返回空 API", path)
	}
	if err := checkPluginABI(api.abi); err != nil {
		lib.close()
		return nil, fmt.Errorf("插件 %s: %w", path, err)
	}
	handle.api = api

	h.mu.Lock()
	h.loaded[path] = handle
	h.mu.Unlock()
	registered = true
	// Name is only known after plugin.register; log at Register time instead.
	return handle, nil
}

// checkPluginABI 校验插件声明的 ABI 版本是否与宿主兼容。
//
// 抽成独立函数是为了能脱离原生 DLL 测试这段逻辑 ——
// 真正的装载路径需要原生插件，而 race 构建下不能加载 Go c-shared 插件。
func checkPluginABI(pluginABI uint64) error {
	return pluginabi.Negotiate(pluginabi.Version{ABI: pluginABI})
}

// UnloadPath unloads by path.
func (h *Host) UnloadPath(path string) bool {
	h.mu.Lock()
	handle, ok := h.loaded[path]
	if ok {
		delete(h.loaded, path)
	}
	h.mu.Unlock()
	if !ok {
		return false
	}
	handle.Unload()
	return true
}

// ShutdownAll unloads everything.
func (h *Host) ShutdownAll() {
	h.mu.Lock()
	handles := make([]*Handle, 0, len(h.loaded))
	for _, x := range h.loaded {
		handles = append(handles, x)
	}
	h.loaded = map[string]*Handle{}
	h.mu.Unlock()
	for _, x := range handles {
		x.Unload()
	}
}

func (x *Handle) SetHostCallHandler(fn HostCallHandler) {
	x.mu.Lock()
	x.onCall = fn
	x.mu.Unlock()
}

// SetHostCallResultSink installs a callback invoked after every host call
// executed by this handle (batched "host" arrays, host.call fallback and the
// cgo trampoline) whose request carries a non-empty id. The sink is invoked
// without holding the handle lock so it may safely enqueue results or call
// back into host code.
func (x *Handle) SetHostCallResultSink(fn func(req pluginabi.RPCRequest, resp pluginabi.RPCResponse)) {
	if x == nil {
		return
	}
	x.mu.Lock()
	x.callResultSink = fn
	x.mu.Unlock()
}

// notifyHostCallResult delivers an executed host-call result to the sink.
// Calls with an empty id are ignored so synchronous/stateless calls never grow
// a response queue.
func (x *Handle) notifyHostCallResult(req pluginabi.RPCRequest, resp pluginabi.RPCResponse) {
	if x == nil || req.ID == "" {
		return
	}
	x.mu.Lock()
	sink := x.callResultSink
	x.mu.Unlock()
	if sink == nil {
		return
	}
	func() {
		defer func() { _ = recover() }()
		sink(req, resp)
	}()
}

// Register performs plugin.register and stores the PluginInfo.
func (x *Handle) Register() (PluginInfo, error) {
	res, err := x.callPlugin(pluginabi.MethodPluginRegister, "")
	if err != nil {
		return x.info, err
	}
	var info PluginInfo
	if err := json.Unmarshal([]byte(res), &info); err != nil {
		return info, fmt.Errorf("plugin.register: bad response %q: %w", res, err)
	}
	if info.Name == "" {
		return PluginInfo{}, fmt.Errorf("plugin.register: empty name")
	}
	if info.Kind == "" && len(info.Adapters) > 0 {
		info.Kind = KindBundle
	}
	switch info.Kind {
	case KindBundle:
		if err := validateBundleAdapters(info.Adapters); err != nil {
			return PluginInfo{}, fmt.Errorf("plugin.register: %w", err)
		}
	default:
		if len(info.Adapters) > 0 {
			return PluginInfo{}, fmt.Errorf("plugin.register: adapters are only valid for kind=%q", KindBundle)
		}
	}
	x.mu.Lock()
	x.info = info
	if info.Kind == KindBundle {
		// A bundle root is kept alive by its derived adapter handles, not by
		// its own registration; once the last derived handle unloads it is
		// physically unloaded.
		x.refs = 0
	} else if x.refs <= 0 {
		// Tolerate directly constructed handles in tests; real loads already
		// start with refs=1.
		x.refs = 1
	}
	if len(info.Permissions) > 0 {
		x.declaredPerms = permissionSet(info.Permissions)
	}
	x.mu.Unlock()
	return info, nil
}

// IsBundle reports whether this handle registered a multi-adapter bundle.
func (x *Handle) IsBundle() bool {
	if x == nil {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.info.Kind == KindBundle
}

// BundleAdapters returns a copy of the logical adapters declared by a bundle.
func (x *Handle) BundleAdapters() []BundleAdapterInfo {
	if x == nil {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.info.Kind != KindBundle || len(x.info.Adapters) == 0 {
		return nil
	}
	out := make([]BundleAdapterInfo, len(x.info.Adapters))
	for i, a := range x.info.Adapters {
		cp := a
		cp.Permissions = append([]string(nil), a.Permissions...)
		if a.Schema != nil {
			cp.Schema = append(json.RawMessage(nil), a.Schema...)
		}
		cp.Tags = append([]string(nil), a.Tags...)
		out[i] = cp
	}
	return out
}

// Path returns the library path this handle was loaded from (empty for
// in-memory handles). Derived bundle handles share their parent's path.
func (x *Handle) Path() string {
	if x == nil {
		return ""
	}
	return x.path
}

// DeriveAdapter creates an independent logical Handle for one adapter
// declared by a bundle root. The derived handle has its own info, permissions,
// host-call handler and Shutdown/Unload lifecycle, while calls are routed
// through bundle.dispatch on the shared parent library. It returns nil when
// the root is not a live bundle, the adapter is not declared, or an active
// derived handle for the same adapter already exists.
func (x *Handle) DeriveAdapter(a BundleAdapterInfo) *Handle {
	if x == nil || x.parent != nil {
		return nil
	}
	if err := validateBundleAdapters([]BundleAdapterInfo{a}); err != nil {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.info.Kind != KindBundle || x.closed.Load() {
		return nil
	}
	declared := false
	for _, ai := range x.info.Adapters {
		if ai.Name == a.Name {
			declared = true
			// Use the declared permissions/schema when the caller passed the
			// minimal binding; otherwise trust the declaration from register.
			if len(a.Permissions) == 0 && len(ai.Permissions) > 0 {
				a.Permissions = ai.Permissions
			}
			if len(a.Schema) == 0 && len(ai.Schema) > 0 {
				a.Schema = ai.Schema
			}
			if a.Version == "" {
				a.Version = ai.Version
			}
			if a.Description == "" {
				a.Description = ai.Description
			}
			break
		}
	}
	if !declared {
		return nil
	}
	if x.derived == nil {
		x.derived = map[string]*Handle{}
	}
	if x.derived[a.Name] != nil {
		return nil
	}
	if x.refs < 0 {
		x.refs = 0
	}
	x.refs++
	info := PluginInfo{
		Name:        a.Name,
		Version:     a.Version,
		Description: a.Description,
		Kind:        KindAdapter,
		Schema:      append(json.RawMessage(nil), a.Schema...),
		Permissions: append([]string(nil), a.Permissions...),
	}
	d := &Handle{
		path:          x.path,
		info:          info,
		logger:        x.logger,
		parent:        x,
		adapterName:   a.Name,
		hostSlot:      x.hostSlot,
		sandbox:       defaultSandboxConfig(),
		declaredPerms: permissionSet(a.Permissions),
	}
	x.derived[a.Name] = d
	return d
}

// Retain acquires an additional reference to a bundle root so callers (for
// example a rescan cache) can keep the parent alive while deriving adapters.
// It reports false for derived handles and closed roots. The matching release
// is Release.
func (x *Handle) Retain() bool {
	if x == nil || x.parent != nil {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed.Load() {
		return false
	}
	if x.refs < 0 {
		x.refs = 0
	}
	x.refs++
	return true
}

// Release drops one reference acquired by Retain (or holds the root's initial
// reference). When the last reference goes away the underlying library is
// unloaded exactly once.
func (x *Handle) Release() {
	if x == nil || x.parent != nil {
		return
	}
	x.mu.Lock()
	if x.refs <= 0 {
		x.mu.Unlock()
		return
	}
	x.refs--
	left := x.refs
	x.mu.Unlock()
	if left <= 0 {
		x.physicalUnload()
	}
}

// Setup passes per-plugin config to the plugin.
func (x *Handle) Setup(configJSON json.RawMessage) error {
	_, err := x.callPlugin(pluginabi.MethodPluginSetup, string(configJSON))
	return err
}

// DispatchEvent forwards an event to the plugin (synchronous).
func (x *Handle) DispatchEvent(eventJSON json.RawMessage) {
	_, _ = x.DispatchEventResult(eventJSON)
}

// DispatchEventResult forwards an event to the plugin and returns the
// unwrapped response "result" (after serving any batched host calls). A
// non-empty envelope error is returned as an error.
func (x *Handle) DispatchEventResult(eventJSON json.RawMessage) (json.RawMessage, error) {
	res, err := x.callPlugin(pluginabi.MethodEventDispatch, string(eventJSON))
	if err != nil {
		return nil, err
	}
	return json.RawMessage(res), nil
}

// CallPlugin invokes an arbitrary method on the plugin. Used by the
// external-adapter wrapper for adapter.* methods.
func (x *Handle) CallPlugin(method string, payload []byte) (json.RawMessage, error) {
	res, err := x.callPlugin(method, string(payload))
	return json.RawMessage(res), err
}

// HostSlot returns the numeric slot this handle is registered under for
// host.call routing (0 when the handle is not registered in the slot table).
func (x *Handle) HostSlot() uint64 {
	if x == nil {
		return 0
	}
	return x.hostSlot
}

// Shutdown asks the plugin to clean up. It is delivered at most once per
// handle; an explicit Shutdown followed by Unload does not call the plugin
// twice.
func (x *Handle) Shutdown() {
	if x == nil {
		return
	}
	x.shutdownOnce.Do(func() {
		if x.closed.Load() {
			return
		}
		if _, err := x.callPlugin(pluginabi.MethodPluginShutdown, ""); err != nil {
			if x.logger != nil {
				x.logger.Warn("plugin shutdown failed", "plugin", x.pluginName(), "err", err)
			}
		}
	})
}

// Closed reports whether the handle has been unloaded (or closed).
//
// 关闭是幂等的：重复调用 Unload 只有第一次生效，后续调用直接返回。
func (x *Handle) Closed() bool {
	if x == nil {
		return true
	}
	return x.closed.Load()
}

// Unload shuts down and frees the library (or, for a bundle-derived adapter
// handle, shuts down only that adapter and drops its reference to the shared
// parent library).
func (x *Handle) Unload() {
	if x == nil {
		return
	}
	// unloadOnce makes Unload idempotent, including concurrent callers:
	// the second caller blocks until the first finishes and then returns.
	x.unloadOnce.Do(func() {
		if x.parent != nil {
			// Derived logical adapter: deliver plugin.shutdown through
			// bundle.dispatch for this adapter only, then release the parent
			// reference. Never touch the library-wide shutdown here.
			x.Shutdown()
			x.closed.Store(true)
			x.parent.releaseDerived(x)
			return
		}
		// Root handle: release the root ownership reference. For a normal
		// plugin this immediately unloads the library. A bundle root is kept
		// alive solely by derived handles: Unload is a no-op while any derived
		// handle remains and physically unloads when the reference count is 0.
		x.mu.Lock()
		bundleRoot := x.info.Kind == KindBundle
		if bundleRoot {
			left := x.refs
			x.mu.Unlock()
			if left <= 0 {
				x.physicalUnload()
			}
			return
		}
		if x.refs <= 0 {
			x.refs = 1
		}
		x.refs--
		left := x.refs
		x.mu.Unlock()
		if left <= 0 {
			x.physicalUnload()
		}
	})
}

// releaseDerived detaches a derived handle from the bundle root and drops its
// reference; the last reference triggers the parent's physical unload.
func (x *Handle) releaseDerived(d *Handle) {
	x.mu.Lock()
	if d != nil && x.derived[d.adapterName] == d {
		delete(x.derived, d.adapterName)
	}
	if x.refs > 0 {
		x.refs--
	}
	left := x.refs
	x.mu.Unlock()
	if left <= 0 {
		x.physicalUnload()
	}
}

// physicalUnload performs the once-only real shutdown of the root library:
// deliver root plugin.shutdown, mark closed, release the native library and
// host slot.
func (x *Handle) physicalUnload() {
	x.physOnce.Do(func() {
		// Deliver plugin.shutdown while the handle is still open, then mark it
		// closed. Shutdown is itself once-only, so a caller that already called
		// Shutdown before Unload does not deliver it twice.
		x.Shutdown()
		x.closed.Store(true)
		x.mu.Lock()
		lib := x.lib
		x.activeDerived = nil
		x.mu.Unlock()
		if lib != nil {
			// lib.close 对 Go c-shared 插件**不会**调用 FreeLibrary，
			// 详见 loader_windows.go / loader_unix.go 的注释。
			lib.close()
		}
		if x.hostSlot != 0 {
			freeHostSlot(x.hostSlot)
		}
	})
}

// callPlugin 是宿主调用第三方插件的唯一边界。
//
// 这里必须做 panic 兜底：第三方插件（尤其是 in-memory / 进程内实现）panic 时，
// 如果不 recover，panic 会沿调用栈冒泡到事件总线 / 主循环，把整个 bot 带崩。
// 因此在插件调用边界统一 recover，并把 panic 转成 error 上报给调用方与日志。
func (x *Handle) callPlugin(method, payload string) (res string, err error) {
	res, err = x.invokePlugin(method, payload)
	if err != nil {
		return "", err
	}
	if method == pluginabi.MethodHostCall {
		// Plugin -> host fallback channel returns an RPCResponse document
		// directly; it is not a plugin response envelope.
		return res, nil
	}
	// Every plugin response may be a protocol envelope carrying a batched
	// "host" array, an "error", and/or a "result". Handling it uniformly makes
	// adapter.* responses (start/send/stop/...) deliver adapter.emit host
	// calls just like event.dispatch/plugin.setup.
	return pluginBoundary(x.pluginName(), method, x.logger, func() (string, error) {
		return x.processPluginResponse(method, res)
	})
}

// invokePlugin performs the raw plugin call without processing the response
// envelope. All panics are contained by pluginBoundary.
func (x *Handle) invokePlugin(method, payload string) (res string, err error) {
	if x.closed.Load() {
		return "", fmt.Errorf("plugin closed")
	}
	if x.parent != nil && x.parent.closed.Load() {
		return "", fmt.Errorf("plugin closed")
	}
	if method == pluginabi.MethodHostCall {
		// Plugin -> host fallback channel. Intercept before touching the
		// plugin's own call entry so no plugin-specific call is needed.
		return pluginBoundary(x.pluginName(), method, x.logger, func() (string, error) {
			return x.dispatchHostCall(payload)
		})
	}
	if x.parent != nil {
		// Bundle-derived logical adapter: every method is forwarded through
		// the shared library's bundle.dispatch entry. The sub-adapter returns
		// its normal response envelope, which the caller processes on this
		// derived handle (so its host calls and permissions apply).
		req, err := json.Marshal(struct {
			Adapter string `json:"adapter"`
			Method  string `json:"method"`
			Payload string `json:"payload"`
		}{Adapter: x.adapterName, Method: method, Payload: payload})
		if err != nil {
			return "", fmt.Errorf("bundle.dispatch encode: %w", err)
		}
		return x.parent.invokeNative(pluginabi.MethodBundleDispatch, string(req), x, x)
	}
	return x.invokeNative(method, payload, x, nil)
}

// invokeNative executes one raw call against the root native library. It
// serializes all native entries with nativeMu (shared by bundle adapters) and
// records the active derived adapter for synchronous host.call routing. The
// lock is released before response-envelope processing.
func (x *Handle) invokeNative(method, payload string, requester, active *Handle) (res string, err error) {
	if requester == nil {
		requester = x
	}
	if x.closed.Load() {
		return "", fmt.Errorf("plugin closed")
	}
	x.mu.Lock()
	api := x.api
	lib := x.lib
	fn := x.callPluginFn
	x.mu.Unlock()

	// For Go c-shared plugins the plugin may return api.callFn == 0 and rely on
	// the host resolving exported symbols by name. We resolve once and cache.
	//
	// 注意：解析结果写回 api 必须在 x.mu 保护下进行，否则并发调用会
	// 对 api.callFn 形成数据竞争（-race 会直接报错）。
	x.mu.Lock()
	if lib != nil && api != nil && api.callFn == 0 {
		if callPtr, err := lib.lookup("plugin_call"); err == nil && callPtr != 0 {
			api.callFn = callPtr
		}
		if shutPtr, err := lib.lookup("plugin_shutdown"); err == nil && shutPtr != 0 {
			api.shutFn = shutPtr
		}
	}
	x.mu.Unlock()

	x.nativeMu.Lock()
	defer x.nativeMu.Unlock()
	if active != nil {
		x.mu.Lock()
		x.activeDerived = active
		x.mu.Unlock()
		defer func() {
			x.mu.Lock()
			if x.activeDerived == active {
				x.activeDerived = nil
			}
			x.mu.Unlock()
		}()
	}

	// 插件调用边界：任何 panic 都被吞掉并转成错误，绝不让它掀翻宿主。
	return pluginBoundary(requester.pluginName(), method, requester.logger, func() (string, error) {
		if x.closed.Load() {
			return "", fmt.Errorf("plugin closed")
		}
		switch {
		case fn != nil:
			// 进程内插件实现（InMemoryPlugin 等）。
			return fn(method, payload)
		case lib == nil:
			// 句柄从未成功装载（lib 为空）：必须给出明确错误，
			// 而不是让 nil 解引用把宿主带崩。
			return "", fmt.Errorf("plugin %s has no native library loaded", requester.pluginName())
		default:
			return lib.callPlugin(api, method, payload)
		}
	})
}

// CallPluginRaw invokes method on the plugin and returns the raw response
// string of the underlying plugin call without processing the response
// envelope (no "host" array execution, no "result" unwrapping, no "error"
// conversion). Callers that need to serialize access to a non-thread-safe
// native plugin can hold their own lock around this call, release it, and then
// call ProcessPluginResponse so re-entrant host callbacks cannot deadlock.
func (x *Handle) CallPluginRaw(method string, payload []byte) (json.RawMessage, error) {
	res, err := x.invokePlugin(method, string(payload))
	if err != nil {
		return nil, err
	}
	return json.RawMessage(res), nil
}

// ProcessPluginResponse handles the optional JSON response envelope returned
// by CallPluginRaw: it serves the batched "host" array, converts a non-empty
// "error" field into a Go error and unwraps a non-null "result". This is the
// same logic used by CallPlugin.
func (x *Handle) ProcessPluginResponse(method string, res json.RawMessage) (json.RawMessage, error) {
	out, err := pluginBoundary(x.pluginName(), method, x.logger, func() (string, error) {
		return x.processPluginResponse(method, string(res))
	})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}

// processPluginResponse parses the optional JSON response envelope:
//
//	{"result": ..., "host": [RPCRequest...], "error": "..."}
//
// Batched host calls are served synchronously; a non-empty error is returned
// as a Go error; a non-null result replaces the raw envelope. Responses that
// are not JSON objects (e.g. adapter.instances returning a bare array) pass
// through unchanged.
func (x *Handle) processPluginResponse(method, res string) (string, error) {
	trimmed := strings.TrimSpace(res)
	if trimmed == "" || trimmed[0] != '{' {
		return res, nil
	}
	var env struct {
		Result json.RawMessage        `json:"result"`
		Host   []pluginabi.RPCRequest `json:"host"`
		Error  string                 `json:"error"`
	}
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return res, nil
	}
	if len(env.Host) > 0 {
		x.serveHostCalls(env.Host)
	}
	if env.Error != "" {
		return "", fmt.Errorf("plugin %s %s: %s", x.pluginName(), method, env.Error)
	}
	if len(env.Result) > 0 && string(env.Result) != "null" {
		return string(env.Result), nil
	}
	return res, nil
}

// dispatchHostCall serves the plugin -> host "host.call" fallback method.
// The payload identifies the sender's host slot, the host method, an optional
// request id and the inner payload. It returns an RPCResponse JSON document.
func (x *Handle) dispatchHostCall(payload string) (string, error) {
	var reqPayload pluginabi.HostCallRequest
	if err := json.Unmarshal([]byte(payload), &reqPayload); err != nil {
		return "", fmt.Errorf("host.call: bad payload: %w", err)
	}
	if reqPayload.Method == "" {
		return "", fmt.Errorf("host.call: missing method")
	}
	hostSlotsMu.Lock()
	registered := hostSlots[reqPayload.Slot]
	hostSlotsMu.Unlock()
	if registered == nil {
		return "", fmt.Errorf("host.call: invalid slot %d", reqPayload.Slot)
	}
	// The host.call fallback must not allow one plugin to address another
	// plugin's host slot (and thereby borrow its granted permissions).
	if x.hostSlot == 0 || reqPayload.Slot != x.hostSlot {
		return "", fmt.Errorf("host.call: invalid slot %d", reqPayload.Slot)
	}
	// Bundle-derived handles share the root's slot but enforce their own
	// permissions and host-call handler, so route to the calling handle.
	target := x
	req := pluginabi.RPCRequest{
		ID:      reqPayload.ID,
		Method:  reqPayload.Method,
		Payload: reqPayload.Payload,
	}
	resp, handled := target.builtinHostResponse(req)
	if !handled {
		target.mu.Lock()
		fn := target.onCall
		target.mu.Unlock()
		if fn == nil {
			return "", fmt.Errorf("host.call: no host call handler for slot %d", reqPayload.Slot)
		}
		resp = invokeHostCall(fn, req, target.logger, target.pluginName())
	}
	if resp.ID == "" {
		resp.ID = req.ID
	}
	target.notifyHostCallResult(req, resp)
	raw, err := json.Marshal(resp)
	if err != nil {
		return "", fmt.Errorf("host.call: encode response: %w", err)
	}
	return string(raw), nil
}

// pluginName 返回插件名（未注册时退化为路径），仅用于日志与错误信息。
func (x *Handle) pluginName() string {
	x.mu.Lock()
	name := x.info.Name
	x.mu.Unlock()
	if name == "" {
		return x.path
	}
	return name
}

// serveHostCalls 服务插件发起的宿主调用。
//
// 宿主侧的回调同样属于「插件可触发的代码路径」，因此这里也做 panic 兜底：
// 一个插件在处理 host.reply 时崩溃，不应该连带其它插件的调用一起失败。
func (x *Handle) serveHostCalls(reqs []pluginabi.RPCRequest) {
	for _, req := range reqs {
		if resp, handled := x.builtinHostResponse(req); handled {
			if resp.ID == "" {
				resp.ID = req.ID
			}
			if resp.Error != "" && x.logger != nil {
				x.logger.Warn("plugin host call rejected",
					"plugin", x.pluginName(), "method", req.Method, "err", resp.Error)
			}
			x.notifyHostCallResult(req, resp)
			continue
		}
		x.mu.Lock()
		fn := x.onCall
		x.mu.Unlock()
		if fn == nil {
			continue
		}
		// 每次调用独立 recover：单个请求出错不影响后续请求。
		resp := invokeHostCall(fn, req, x.logger, x.pluginName())
		if resp.ID == "" {
			resp.ID = req.ID
		}
		x.notifyHostCallResult(req, resp)
	}
}

// invokeHostCall invokes a host callback with panic containment. A panic is
// converted into an RPCResponse error so synchronous callers (host.call) get
// a structured reply instead of crashing the host.
func invokeHostCall(fn HostCallHandler, req pluginabi.RPCRequest, logger *slog.Logger, plugin string) (resp pluginabi.RPCResponse) {
	defer func() {
		if r := recover(); r != nil {
			if logger != nil {
				logger.Error("plugin host-call panic contained",
					"plugin", plugin, "method", req.Method, "err", r)
			}
			resp = pluginabi.RPCResponse{ID: req.ID, Error: fmt.Sprintf("host callback panic: %v", r)}
		}
	}()
	return fn(req)
}

// hostCall is invoked from the C trampoline (cgo builds): (slot, method,
// payload) -> string. On no-cgo builds, host calls arrive as "host.call"
// plugin->plugin calls handled in Handle.callPlugin.
//
// 这条路径由 C 侧直接回调，panic 一旦跨过 cgo 边界就是进程级致命错误，
// 因此必须在这里兜底：插件侧的回调 panic 只能被吞掉并返回空串。
func hostCall(slot uint64, method, payload string) (out string) {
	defer func() {
		if r := recover(); r != nil {
			out = ""
		}
	}()
	hostSlotsMu.Lock()
	x := hostSlots[slot]
	hostSlotsMu.Unlock()
	if x == nil {
		return ""
	}
	// Synchronous C trampoline calls arrive with the shared bundle root slot
	// while a derived adapter's native call is in flight; route them to that
	// adapter so its permissions and host-call handler apply.
	x.mu.Lock()
	active := x.activeDerived
	x.mu.Unlock()
	if active != nil {
		x = active
	}
	var req pluginabi.RPCRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		req = pluginabi.RPCRequest{Method: method, Payload: json.RawMessage(payload)}
	}
	if req.Method == "" {
		req = pluginabi.RPCRequest{Method: method, Payload: json.RawMessage(payload)}
	}
	if resp, handled := x.builtinHostResponse(req); handled {
		if resp.ID == "" {
			resp.ID = req.ID
		}
		x.notifyHostCallResult(req, resp)
		raw, _ := json.Marshal(resp)
		return string(raw)
	}
	x.mu.Lock()
	fn := x.onCall
	x.mu.Unlock()
	if fn == nil {
		return ""
	}
	resp := invokeHostCall(fn, req, x.logger, x.pluginName())
	if resp.ID == "" {
		resp.ID = req.ID
	}
	x.notifyHostCallResult(req, resp)
	raw, _ := json.Marshal(resp)
	return string(raw)
}
