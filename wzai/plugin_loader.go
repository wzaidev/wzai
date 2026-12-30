package wzai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
	servicescreenshot "github.com/wzai/wzai/service/screenshot"
)

// externalPluginPaths remembers the exact library path each registered
// external plugin came from, so reload never relies on a name+"*"+ext glob
// (which could match echo_c or echo2 for plugin "echo").
var (
	externalPluginPathsMu sync.Mutex
	externalPluginPaths   = map[string]map[string]string{} // canonical cwd -> plugin name -> path
)

// loadExternalPluginHandle is the native loader seam used by scan/reload. Tests
// replace it to inject in-memory handles without a real dynamic library.
var loadExternalPluginHandle = func(host *pluginhost.Host, path string) (*pluginhost.Handle, error) {
	return host.Load(path)
}

// loadedBundleLibrary caches a loaded bundle root per deployment+path so a
// rescan (ReloadExternalPlugins after permission approval) reuses the same
// shared native library and its serialization lock instead of re-opening and
// re-initialising it. The cache holds no reference itself; each scan retains
// the root while deriving adapters and releases it afterwards. Closed entries
// are discarded on the next lookup.
type loadedBundleLibrary struct {
	info pluginhost.PluginInfo
	root *pluginhost.Handle
}

var (
	loadedBundleLibrariesMu sync.Mutex
	loadedBundleLibraries   = map[string]*loadedBundleLibrary{}
)

func bundleLibraryKey(cwd, path string) string {
	return canonicalCWD(cwd) + "\x00" + filepath.Clean(path)
}

func lookupLoadedBundle(key string) *loadedBundleLibrary {
	loadedBundleLibrariesMu.Lock()
	defer loadedBundleLibrariesMu.Unlock()
	entry := loadedBundleLibraries[key]
	if entry != nil && entry.root != nil && entry.root.Closed() {
		delete(loadedBundleLibraries, key)
		return nil
	}
	return entry
}

func storeLoadedBundle(key string, info pluginhost.PluginInfo, root *pluginhost.Handle) {
	loadedBundleLibrariesMu.Lock()
	loadedBundleLibraries[key] = &loadedBundleLibrary{info: info, root: root}
	loadedBundleLibrariesMu.Unlock()
}

func removeLoadedBundle(key string, root *pluginhost.Handle) {
	loadedBundleLibrariesMu.Lock()
	if e := loadedBundleLibraries[key]; e != nil && (root == nil || e.root == root) {
		delete(loadedBundleLibraries, key)
	}
	loadedBundleLibrariesMu.Unlock()
}

func rememberExternalPluginPath(cwd, name, path string) {
	if name == "" || path == "" {
		return
	}
	key := canonicalCWD(cwd)
	externalPluginPathsMu.Lock()
	if externalPluginPaths[key] == nil {
		externalPluginPaths[key] = map[string]string{}
	}
	externalPluginPaths[key][name] = path
	externalPluginPathsMu.Unlock()
}

func lookupExternalPluginPath(cwd, name, dir, ext string) (string, bool) {
	key := canonicalCWD(cwd)
	externalPluginPathsMu.Lock()
	recorded := ""
	if m := externalPluginPaths[key]; m != nil {
		recorded = m[name]
	}
	externalPluginPathsMu.Unlock()
	if recorded != "" {
		if _, err := os.Stat(recorded); err == nil {
			return recorded, true
		}
	}
	// Exact filename match: <name><ext>. Never a glob/prefix match.
	exact := filepath.Join(dir, name+ext)
	if _, err := os.Stat(exact); err == nil {
		return exact, true
	}
	return "", false
}

// externalEntry is one native library discovered in ExternalDir, already
// registered with its plugin so the kind is known.
type externalEntry struct {
	info   pluginhost.PluginInfo
	handle *pluginhost.Handle
	path   string
}

// scanExternalPlugins loads every native library under ExternalDir exactly
// once, registers it, and partitions the results:
//
//   - kind:"adapter" entries are registered into the core adapter registry so
//     `adapters.<name>` works like a builtin adapter;
//   - everything else is returned as a Plugin for the normal plugin lifecycle.
//
// Loading once matters: dlopen/dlclose cycles are expensive and Windows cannot
// reliably reload a C plugin that was unloaded in the same process.
func (r *Runtime) scanExternalPlugins() []Plugin {
	ResetPluginPermissionObservations(r.cwd)
	dir := r.cfg.ExternalDir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(r.cwd, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			r.logger.Warn("external plugin scan failed", "dir", dir, "err", err)
			observePluginPermissions(r.cwd, "<scan>", dir, "", nil,
				PluginPermissionStatusError, "external plugin scan failed: "+err.Error())
		}
		return nil
	}

	host := pluginhost.New(r.logger)
	var plugins []Plugin
	var failures []string

	for _, e := range entries {
		if e.IsDir() || !pluginhost.IsPluginFile(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		cacheKey := bundleLibraryKey(r.cwd, path)
		var handle *pluginhost.Handle
		var info pluginhost.PluginInfo
		reusedBundle := false
		cached := lookupLoadedBundle(cacheKey)
		if cached != nil && cached.root != nil && cached.root.Retain() {
			// Reuse the already-loaded bundle library so we neither re-open nor
			// re-initialise it; Rescan only derives handles for new adapters.
			handle = cached.root
			info = cached.info
			reusedBundle = true
		} else {
			if cached != nil {
				removeLoadedBundle(cacheKey, cached.root)
			}
			handle, err = loadExternalPluginHandle(host, path)
			if err != nil {
				failures = append(failures, fmt.Sprintf("%s: load: %v", e.Name(), err))
				observePluginPermissions(r.cwd, e.Name(), path, "", nil,
					PluginPermissionStatusError, "load: "+err.Error())
				continue
			}
			info, err = handle.Register()
			if err != nil {
				failures = append(failures, fmt.Sprintf("%s: register: %v", e.Name(), err))
				observePluginPermissions(r.cwd, e.Name(), path, "", nil,
					PluginPermissionStatusError, "register: "+err.Error())
				handle.Unload()
				continue
			}
			if info.Kind == pluginhost.KindBundle {
				storeLoadedBundle(cacheKey, info, handle)
			}
		}
		if info.Kind == pluginhost.KindBundle || handle.IsBundle() {
			// Hold one root reference for this scan so a temporarily empty
			// adapter set (all skipped/pending) does not unload the library
			// before the remaining adapters are examined. Cached roots already
			// retained above; fresh roots are retained here.
			if !reusedBundle {
				handle.Retain()
			}
			r.processBundleAdapters(info, handle, path, &failures)
			// Drop this scan's reference; the library itself is unloaded once
			// every derived adapter handle is gone.
			handle.Release()
			if handle.Closed() {
				removeLoadedBundle(cacheKey, handle)
			}
			continue
		}
		rememberExternalPluginPath(r.cwd, info.Name, path)
		kind := info.Kind
		if kind == "" {
			kind = "plugin"
		}
		if r.externalDisabled(info.Name) {
			r.logger.Info("external plugin disabled by config", "plugin", info.Name)
			observePluginPermissions(r.cwd, info.Name, path, kind, info.Permissions,
				PluginPermissionStatusDisabled, "disabled by config")
			handle.Unload()
			continue
		}
		if info.Kind == "adapter" {
			if _, exists := core.GetAdapterDefinition(info.Name); exists {
				if isExternalAdapterRegistered(r.cwd, info.Name) {
					// Already registered by a previous scan; its Start checks
					// the permission store again, so release the new handle.
					observePluginPermissions(r.cwd, info.Name, path, "adapter", info.Permissions, "", "")
					handle.Unload()
					continue
				}
				r.logger.Warn("external adapter shadows existing adapter name, skipped", "adapter", info.Name)
				observePluginPermissions(r.cwd, info.Name, path, "adapter", info.Permissions,
					PluginPermissionStatusError, "adapter name shadows existing adapter")
				handle.Unload()
				continue
			}
			// registerExternalAdapter evaluates permissions and registers a
			// definition whose Start is blocked until approval; the adapter's
			// adapter.start RPC is never invoked while pending.
			r.registerExternalAdapter(info, handle)
			continue
		}
		// During a rescan after permission approval, plugins that are already
		// loaded are left untouched; release the freshly opened handle.
		r.pluginMu.Lock()
		_, alreadyLoaded := r.plugins[info.Name]
		r.pluginMu.Unlock()
		if alreadyLoaded {
			observePluginPermissions(r.cwd, info.Name, path, kind, info.Permissions, "", "")
			handle.Unload()
			continue
		}
		outcome := evaluatePluginPermissions(r.cwd, info.Name, info.Permissions)
		if outcome.StoreError != nil {
			r.logger.Warn("plugin permission store unreadable; failing closed",
				"plugin", info.Name, "err", outcome.StoreError)
		}
		if len(outcome.Missing) > 0 {
			r.logger.Warn("external plugin awaiting permission approval",
				"plugin", info.Name, "pending_permissions", outcome.Missing)
			observePluginPermissions(r.cwd, info.Name, path, kind, info.Permissions, "",
				"awaiting approval for: "+strings.Join(outcome.Missing, ", "))
			// Do not run setup or keep the library loaded while blocked.
			handle.Unload()
			continue
		}
		plugins = append(plugins, r.wrapExternalPluginWithPath(info, handle, path))
	}

	// One consolidated report instead of N interleaved stack traces
	// (karin's missing-dependency summary).
	if len(failures) > 0 {
		r.logger.Warn("some external plugins could not be loaded", "count", len(failures))
		for _, f := range failures {
			r.logger.Warn("  " + f)
		}
	}

	sort.SliceStable(plugins, func(i, j int) bool { return plugins[i].Priority < plugins[j].Priority })
	return plugins
}

// processBundleAdapters derives one independent logical handle per adapter
// declared by a bundle library and registers each as a normal external adapter
// definition. Skipped adapters release their derived handle (never the whole
// library) and record their own permission observation keyed by adapter name.
func (r *Runtime) processBundleAdapters(info pluginhost.PluginInfo, root *pluginhost.Handle, path string, failures *[]string) {
	for _, adapter := range info.Adapters {
		rememberExternalPluginPath(r.cwd, adapter.Name, path)
		if _, exists := core.GetAdapterDefinition(adapter.Name); exists && isExternalAdapterRegistered(r.cwd, adapter.Name) {
			// Already registered by a previous scan; keep the existing
			// definition/handle and do not derive a duplicate or shut it down.
			observePluginPermissions(r.cwd, adapter.Name, path, "adapter", adapter.Permissions, "", "")
			continue
		}
		derived := root.DeriveAdapter(adapter)
		if derived == nil {
			if failures != nil {
				*failures = append(*failures, fmt.Sprintf("%s: adapter %q: derive failed", filepath.Base(path), adapter.Name))
			}
			r.logger.Warn("bundle adapter could not be derived", "adapter", adapter.Name, "path", path)
			observePluginPermissions(r.cwd, adapter.Name, path, "adapter", adapter.Permissions,
				PluginPermissionStatusError, "invalid or duplicate bundle adapter")
			continue
		}
		if r.externalDisabled(adapter.Name) {
			r.logger.Info("external adapter disabled by config", "adapter", adapter.Name)
			observePluginPermissions(r.cwd, adapter.Name, path, "adapter", adapter.Permissions,
				PluginPermissionStatusDisabled, "disabled by config")
			derived.Unload()
			continue
		}
		if _, exists := core.GetAdapterDefinition(adapter.Name); exists {
			if isExternalAdapterRegistered(r.cwd, adapter.Name) {
				observePluginPermissions(r.cwd, adapter.Name, path, "adapter", adapter.Permissions, "", "")
				derived.Unload()
				continue
			}
			r.logger.Warn("external adapter shadows existing adapter name, skipped", "adapter", adapter.Name)
			observePluginPermissions(r.cwd, adapter.Name, path, "adapter", adapter.Permissions,
				PluginPermissionStatusError, "adapter name shadows existing adapter")
			derived.Unload()
			continue
		}
		outcome := evaluatePluginPermissions(r.cwd, adapter.Name, adapter.Permissions)
		if outcome.StoreError != nil {
			r.logger.Warn("adapter permission store unreadable; failing closed",
				"adapter", adapter.Name, "err", outcome.StoreError)
		}
		if len(outcome.Missing) > 0 {
			r.logger.Warn("external adapter awaiting permission approval",
				"adapter", adapter.Name, "pending_permissions", outcome.Missing)
			observePluginPermissions(r.cwd, adapter.Name, path, "adapter", adapter.Permissions, "",
				"awaiting approval for: "+strings.Join(outcome.Missing, ", "))
			derived.Unload()
			continue
		}
		ainfo := pluginhost.PluginInfo{
			Name:        adapter.Name,
			Version:     adapter.Version,
			Description: adapter.Description,
			Kind:        pluginhost.KindAdapter,
			Schema:      adapter.Schema,
			Permissions: adapter.Permissions,
		}
		r.registerExternalAdapterWithPath(ainfo, derived, path)
	}
}

// externalDisabled reports whether config explicitly disables a plugin.
// Configs loaded from YAML/JSON default an omitted `enabled` to true, so only
// an explicit `enabled: false` yields false here.
func (r *Runtime) externalDisabled(name string) bool {
	if r.cfg == nil || r.cfg.External == nil {
		return false
	}
	ec, ok := r.cfg.External[name]
	return ok && !ec.Enabled
}

// loadExternalPlugins is kept for compatibility: it performs the single scan
// and returns the plugin-kind entries.
func (r *Runtime) loadExternalPlugins() ([]Plugin, error) {
	return r.scanExternalPlugins(), nil
}

const maxPluginPollPendingResponses = 256

// externalPluginState owns one wrapped ordinary external plugin handle: it
// serializes raw native calls (event.dispatch / plugin.poll / plugin.setup)
// and buffers host-call results to acknowledge on the next plugin.poll.
type externalPluginState struct {
	name   string
	handle *pluginhost.Handle
	owner  *Runtime

	// callMu serializes raw calls into the native plugin. Response envelope
	// processing (which may serve host callbacks) happens after callMu is
	// released so callbacks cannot self-deadlock the native library.
	callMu sync.Mutex

	pendingMu sync.Mutex
	pending   []pluginabi.RPCResponse

	pollMu   sync.Mutex
	pollStop chan struct{}
	pollDone chan struct{}
}

func (s *externalPluginState) logDebug(msg string, args ...any) {
	if s != nil && s.owner != nil && s.owner.logger != nil {
		s.owner.logger.Debug(msg, args...)
	}
}

func (s *externalPluginState) logWarn(msg string, args ...any) {
	if s != nil && s.owner != nil && s.owner.logger != nil {
		s.owner.logger.Warn(msg, args...)
	}
}

// recordHostCallResult queues a host-call result for the next plugin.poll.
// Empty ids and calls beyond the bounded queue are ignored/pruned so the queue
// cannot grow without limit if a plugin never polls.
func (s *externalPluginState) recordHostCallResult(req pluginabi.RPCRequest, resp pluginabi.RPCResponse) {
	if s == nil || req.ID == "" {
		return
	}
	entry := pluginabi.RPCResponse{ID: req.ID, Error: resp.Error}
	if len(resp.Result) > 0 {
		entry.Result = append(json.RawMessage(nil), resp.Result...)
	}
	s.pendingMu.Lock()
	s.pending = append(s.pending, entry)
	if len(s.pending) > maxPluginPollPendingResponses {
		cut := len(s.pending) - maxPluginPollPendingResponses
		s.pending = append([]pluginabi.RPCResponse(nil), s.pending[cut:]...)
	}
	s.pendingMu.Unlock()
}

// drainPending atomically takes all queued host-call results.
func (s *externalPluginState) drainPending() []pluginabi.RPCResponse {
	if s == nil {
		return nil
	}
	s.pendingMu.Lock()
	if len(s.pending) == 0 {
		s.pendingMu.Unlock()
		return nil
	}
	out := s.pending
	s.pending = nil
	s.pendingMu.Unlock()
	return out
}

// nextPollPayload builds the plugin.poll payload: {} when there are no
// pending results, otherwise {"responses":[...]}.
func (s *externalPluginState) nextPollPayload() []byte {
	pending := s.drainPending()
	if len(pending) == 0 {
		return []byte(`{}`)
	}
	payload, err := json.Marshal(struct {
		Responses []pluginabi.RPCResponse `json:"responses"`
	}{Responses: pending})
	if err != nil {
		return []byte(`{}`)
	}
	return payload
}

var errPluginPollAborted = errors.New("plugin poll stopped")

func (s *externalPluginState) invokeRaw(method string, payload []byte) (json.RawMessage, error) {
	return s.invokeRawAbortable(method, payload, nil)
}

// invokeRawAbortable serializes a raw native call and aborts before touching
// the plugin if abort was closed while waiting for the call lock. This keeps
// an exited poll loop from entering the handle later after teardown.
func (s *externalPluginState) invokeRawAbortable(method string, payload []byte, abort <-chan struct{}) (json.RawMessage, error) {
	if s == nil || s.handle == nil {
		return nil, errors.New("plugin handle unavailable")
	}
	if abort != nil {
		select {
		case <-abort:
			return nil, errPluginPollAborted
		default:
		}
	}
	s.callMu.Lock()
	defer s.callMu.Unlock()
	if abort != nil {
		select {
		case <-abort:
			return nil, errPluginPollAborted
		default:
		}
	}
	if s.handle.Closed() {
		return nil, errors.New("plugin closed")
	}
	return s.handle.CallPluginRaw(method, payload)
}

func (s *externalPluginState) process(method string, raw json.RawMessage) (json.RawMessage, error) {
	if s == nil || s.handle == nil {
		return nil, errors.New("plugin handle unavailable")
	}
	return s.handle.ProcessPluginResponse(method, raw)
}

// closeHandle shuts down and unloads the handle after serializing with any
// in-flight raw call. If a timed-out/stuck native call still holds the call
// lock beyond the bounded wait, shutdown/unload is deferred until that call
// returns so teardown can never hang forever or enter the library concurrently.
func (s *externalPluginState) closeHandle() {
	if s == nil || s.handle == nil {
		return
	}
	handle := s.handle
	deadline := time.Now().Add(adapterStopCallWait)
	locked := false
	for {
		if s.callMu.TryLock() {
			locked = true
			break
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if locked {
		s.callMu.Unlock()
		handle.Shutdown()
		handle.Unload()
		return
	}
	go func() {
		s.callMu.Lock()
		s.callMu.Unlock()
		handle.Shutdown()
		handle.Unload()
	}()
}

// pluginEventResultStops reports whether an event.dispatch result requests
// propagation to stop (handled:true or stop:true).
func pluginEventResultStops(res json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(res))
	if trimmed == "" || trimmed[0] != '{' {
		return false
	}
	var m struct {
		Handled bool `json:"handled"`
		Stop    bool `json:"stop"`
	}
	if json.Unmarshal(res, &m) != nil {
		return false
	}
	return m.Handled || m.Stop
}

func (s *externalPluginState) stopPoll() {
	if s == nil {
		return
	}
	s.pollMu.Lock()
	stop := s.pollStop
	done := s.pollDone
	s.pollStop = nil
	s.pollDone = nil
	s.pollMu.Unlock()
	if stop != nil {
		close(stop)
	}
	if done != nil {
		<-done
	}
}

func (s *externalPluginState) startPoll(cfg map[string]any) {
	if s == nil || s.handle == nil || s.handle.Closed() {
		return
	}
	interval, enabled := pluginPollIntervalFromConfig(cfg)
	if !enabled {
		return
	}
	timeout := pluginPollTimeoutFromConfig(cfg)
	stop := make(chan struct{})
	done := make(chan struct{})
	s.pollMu.Lock()
	s.pollStop = stop
	s.pollDone = done
	s.pollMu.Unlock()
	go s.pollLoop(interval, timeout, stop, done)
}

type pluginPollResult struct {
	raw json.RawMessage
	err error
}

func (s *externalPluginState) pollLoop(interval, timeout time.Duration, stop <-chan struct{}, done chan struct{}) {
	abort := make(chan struct{})
	var abortOnce sync.Once
	abortNow := func() { abortOnce.Do(func() { close(abort) }) }
	defer func() {
		abortNow()
		close(done)
	}()
	consecutive := 0
	lastErr := ""
	wait := interval
	for {
		if s.handle == nil || s.handle.Closed() {
			return
		}
		timer := time.NewTimer(wait)
		select {
		case <-stop:
			stopTimer(timer)
			return
		case <-timer.C:
		}
		if s.handle == nil || s.handle.Closed() {
			return
		}
		payload := s.nextPollPayload()
		// The raw native call runs in its own goroutine only so a stuck
		// plugin.poll can be timed out without blocking the loop. Response
		// envelope processing happens here after the call returns, so no host
		// callbacks run after the loop exits.
		resCh := make(chan pluginPollResult, 1)
		go func(p []byte) {
			raw, err := s.invokeRawAbortable(pluginabi.MethodPluginPoll, p, abort)
			resCh <- pluginPollResult{raw: raw, err: err}
		}(payload)
		callTimer := time.NewTimer(timeout)
		var result pluginPollResult
		select {
		case <-stop:
			stopTimer(callTimer)
			abortNow()
			// Give an already in-flight quick call a brief chance to return
			// before teardown touches the handle; a stuck call is abandoned.
			drain := time.NewTimer(adapterStopCallWait)
			select {
			case <-resCh:
				stopTimer(drain)
			case <-drain.C:
			}
			return
		case <-callTimer.C:
			s.logWarn("external plugin poll timed out; stopping poll loop",
				"plugin", s.name, "timeout", timeout)
			return
		case result = <-resCh:
			stopTimer(callTimer)
		}
		var err error
		var pollRes json.RawMessage
		if result.err != nil {
			err = result.err
		} else {
			pollRes, err = s.process(pluginabi.MethodPluginPoll, result.raw)
		}
		if err == nil && isPollUnsupportedResult(pollRes) {
			s.logDebug("external plugin plugin.poll reported unsupported; polling disabled",
				"plugin", s.name, "result", strings.TrimSpace(string(pollRes)))
			return
		}
		if err != nil {
			if isPollTerminalError(err) {
				s.logDebug("external plugin plugin.poll unsupported; polling disabled",
					"plugin", s.name, "err", err)
				return
			}
			consecutive++
			msg := err.Error()
			if consecutive == 1 || msg != lastErr {
				s.logWarn("external plugin poll failed", "plugin", s.name, "err", err)
			} else {
				s.logDebug("external plugin poll failed again",
					"plugin", s.name, "err", err, "consecutive", consecutive)
			}
			lastErr = msg
			wait = adapterPollBackoff(interval, consecutive)
			continue
		}
		consecutive = 0
		lastErr = ""
		wait = interval
	}
}

// wrapExternalPlugin adapts a loaded native plugin to the Plugin contract.
// Events are forwarded to the plugin over JSON-RPC as serialized *core.Event;
// plugin->host calls (reply/send/log/getConfig/getService) are served here.
func (r *Runtime) wrapExternalPlugin(info pluginhost.PluginInfo, handle *pluginhost.Handle) Plugin {
	return r.wrapExternalPluginWithPath(info, handle, "")
}

func (r *Runtime) wrapExternalPluginWithPath(info pluginhost.PluginInfo, handle *pluginhost.Handle, path string) Plugin {
	if path != "" {
		rememberExternalPluginPath(r.cwd, info.Name, path)
	}
	initOutcome := r.applyPermissionsToHandle(info, handle)
	if initOutcome.StoreError != nil {
		r.logger.Warn("plugin permission store unreadable; failing closed",
			"plugin", info.Name, "err", initOutcome.StoreError)
	}
	if r.externalDisabled(info.Name) {
		observePluginPermissions(r.cwd, info.Name, path, "plugin", info.Permissions,
			PluginPermissionStatusDisabled, "disabled by config")
	} else {
		observePluginPermissions(r.cwd, info.Name, path, "plugin", info.Permissions, "", "")
	}
	priority := info.Priority
	if r.cfg != nil && r.cfg.External != nil {
		if ec, ok := r.cfg.External[info.Name]; ok && ec.Priority != 0 {
			priority = ec.Priority
		}
	}
	p := DefinePlugin(Plugin{
		Name:        info.Name,
		Version:     info.Version,
		Description: info.Description,
		Priority:    priority,
	})

	// host call handler served to the plugin
	handle.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		switch req.Method {
		case pluginabi.MethodHostLog:
			var m struct {
				Level string `json:"level"`
				Msg   string `json:"msg"`
			}
			json.Unmarshal(req.Payload, &m)
			r.logger.Info("[ext] "+m.Msg, "plugin", info.Name, "level", m.Level)
			return pluginabi.RPCResponse{ID: req.ID}
		case pluginabi.MethodHostGetConfig:
			raw, _ := json.Marshal(r.cfg)
			return pluginabi.RPCResponse{ID: req.ID, Result: raw}
		case pluginabi.MethodHostGetPluginConfig:
			raw, _ := json.Marshal(r.externalConfig(info.Name))
			return pluginabi.RPCResponse{ID: req.ID, Result: raw}
		case pluginabi.MethodHostGetService:
			var name string
			json.Unmarshal(req.Payload, &name)
			if api, ok := r.GetService(name); ok {
				raw, err := json.Marshal(api)
				if err == nil {
					return pluginabi.RPCResponse{ID: req.ID, Result: raw}
				}
			}
			return pluginabi.RPCResponse{ID: req.ID, Error: "service not found: " + name}
		case pluginabi.MethodHostReply:
			var m struct {
				BotID   string             `json:"bot_id"`
				Adapter string             `json:"adapter"`
				Target  core.MessageTarget `json:"target"`
				Message json.RawMessage    `json:"message"`
			}
			if err := json.Unmarshal(req.Payload, &m); err != nil {
				return pluginabi.RPCResponse{ID: req.ID, Error: err.Error()}
			}
			bot := r.findBot(m.Adapter, m.BotID)
			if bot == nil {
				return pluginabi.RPCResponse{ID: req.ID, Error: "bot not found"}
			}
			msg, err := decodeMessage(m.Message)
			if err != nil {
				return pluginabi.RPCResponse{ID: req.ID, Error: err.Error()}
			}
			sent, err := bot.SendMessage(m.Target, msg)
			if err != nil {
				return pluginabi.RPCResponse{ID: req.ID, Error: err.Error()}
			}
			raw, _ := json.Marshal(sent)
			return pluginabi.RPCResponse{ID: req.ID, Result: raw}
		case pluginabi.MethodHostSend:
			// Active send: same shape as reply but with an explicit target.
			var m struct {
				BotID   string             `json:"bot_id"`
				Adapter string             `json:"adapter"`
				Target  core.MessageTarget `json:"target"`
				Message json.RawMessage    `json:"message"`
			}
			if err := json.Unmarshal(req.Payload, &m); err != nil {
				return pluginabi.RPCResponse{ID: req.ID, Error: err.Error()}
			}
			bot := r.findBot(m.Adapter, m.BotID)
			if bot == nil {
				return pluginabi.RPCResponse{ID: req.ID, Error: "bot not found"}
			}
			msg, err := decodeMessage(m.Message)
			if err != nil {
				return pluginabi.RPCResponse{ID: req.ID, Error: err.Error()}
			}
			sent, err := bot.SendMessage(m.Target, msg)
			if err != nil {
				return pluginabi.RPCResponse{ID: req.ID, Error: err.Error()}
			}
			raw, _ := json.Marshal(sent)
			return pluginabi.RPCResponse{ID: req.ID, Result: raw}
		case pluginabi.MethodHostScreenshot:
			return r.hostScreenshot(req)
		case pluginabi.MethodHostAPI:
			return r.hostAPI(req)
		case pluginabi.MethodHostRuntimeInfo:
			return r.hostRuntimeInfo(req)
		}
		return pluginabi.RPCResponse{ID: req.ID, Error: "unknown method: " + req.Method}
	})
	state := &externalPluginState{name: info.Name, handle: handle, owner: r}
	handle.SetHostCallResultSink(state.recordHostCallResult)

	p.Setup = func(ctx *Context) (func(), error) {
		// Re-evaluate permissions at setup time so a grant persisted after
		// wrapping (or after a pending scan) takes effect on reload/start.
		outcome := r.applyPermissionsToHandle(info, handle)
		if r.externalDisabled(info.Name) {
			observePluginPermissions(r.cwd, info.Name, path, "plugin", info.Permissions,
				PluginPermissionStatusDisabled, "disabled by config")
			handle.Unload()
			return nil, fmt.Errorf("external plugin %s is disabled by config", info.Name)
		}
		observePluginPermissions(r.cwd, info.Name, path, "plugin", info.Permissions, "", "")
		if len(outcome.Missing) > 0 {
			r.logger.Warn("external plugin blocked by permissions",
				"plugin", info.Name, "pending_permissions", outcome.Missing)
			handle.Unload()
			return nil, fmt.Errorf("external plugin %s permission blocked: missing %s",
				info.Name, strings.Join(outcome.Missing, ", "))
		}
		if outcome.StoreError != nil {
			r.logger.Warn("plugin permission store unreadable",
				"plugin", info.Name, "err", outcome.StoreError)
		}
		cfgJSON, _ := json.Marshal(r.externalConfig(info.Name))
		if err := handle.Setup(cfgJSON); err != nil {
			// No cleanup will be registered when setup fails; release the
			// handle so its plugin.shutdown still runs exactly once.
			handle.Unload()
			return nil, fmt.Errorf("external plugin %s setup: %w", info.Name, err)
		}

		// register a bus handler that forwards events to the plugin
		ctx.Handle("*", func(ev *core.Event) {
			if ev.Kind == core.KindMeta && (ev.Type == "runtime:ready" || ev.Type == "runtime:shutdown") {
				return // don't forward meta lifecycle as content events
			}
			raw, err := json.Marshal(serializeEvent(ev))
			if err != nil {
				return
			}
			rawResp, err := state.invokeRaw(pluginabi.MethodEventDispatch, raw)
			if err != nil {
				state.logDebug("external plugin event dispatch failed",
					"plugin", info.Name, "err", err)
				return
			}
			stopRaw := pluginEventResultStops(rawResp)
			res, err := state.process(pluginabi.MethodEventDispatch, rawResp)
			if err != nil {
				state.logDebug("external plugin event dispatch failed",
					"plugin", info.Name, "err", err)
				return
			}
			if stopRaw || pluginEventResultStops(res) {
				ev.Stop()
			}
		})

		// After setup succeeds, start draining async plugin -> host traffic
		// (plugin.poll). Cleanup stops and waits for poll before shutdown/unload.
		state.startPoll(r.externalConfig(info.Name))

		return func() {
			state.stopPoll()
			// Shutdown is delivered once; Unload is idempotent and also calls
			// Shutdown as a fallback if the handle was never shut down here.
			state.closeHandle()
		}, nil
	}
	return p
}

// hostScreenshot serves host.screenshot: render HTML through the screenshot
// service and return the image bytes as base64 without exposing the temp path.
func (r *Runtime) hostScreenshot(req pluginabi.RPCRequest) pluginabi.RPCResponse {
	var m struct {
		HTML           string  `json:"html"`
		Width          int     `json:"width"`
		Height         int     `json:"height"`
		FullPage       bool    `json:"full_page"`
		Type           string  `json:"type"`
		Quality        int     `json:"quality"`
		WaitUntil      string  `json:"wait_until"`
		TimeoutSeconds float64 `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(req.Payload, &m); err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: truncateHostError("host.screenshot: invalid payload: "+err.Error(), 512)}
	}
	if strings.TrimSpace(m.HTML) == "" {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.screenshot: html is required"}
	}
	const maxScreenshotHTML = 2 << 20 // 2 MiB
	if len(m.HTML) > maxScreenshotHTML {
		return pluginabi.RPCResponse{ID: req.ID, Error: fmt.Sprintf("host.screenshot: html exceeds %d bytes", maxScreenshotHTML)}
	}
	svcAny, ok := r.GetService("screenshot")
	if !ok || svcAny == nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "screenshot service unavailable"}
	}
	svc, ok := svcAny.(*servicescreenshot.Service)
	if !ok || svc == nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "screenshot service unavailable"}
	}
	timeout := 30 * time.Second
	if m.TimeoutSeconds > 0 {
		timeout = time.Duration(m.TimeoutSeconds * float64(time.Second))
		if timeout > 120*time.Second {
			timeout = 120 * time.Second
		}
		if timeout <= 0 {
			timeout = time.Second
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	path, err := svc.Screenshot(ctx, m.HTML, &servicescreenshot.Options{
		Width:     m.Width,
		Height:    m.Height,
		FullPage:  m.FullPage,
		Type:      m.Type,
		Quality:   m.Quality,
		WaitUntil: m.WaitUntil,
	})
	if err != nil {
		msg := err.Error()
		if dir := svc.Dir(); dir != "" {
			msg = strings.ReplaceAll(msg, dir, "<screenshot>")
		}
		return pluginabi.RPCResponse{ID: req.ID, Error: truncateHostError("host.screenshot: "+msg, 512)}
	}
	defer func() {
		if path != "" {
			_ = os.Remove(path)
		}
	}()
	data, err := os.ReadFile(path)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: truncateHostError("host.screenshot: read result failed: "+err.Error(), 512)}
	}
	typ := strings.ToLower(strings.TrimSpace(m.Type))
	mime := "image/png"
	if typ == "jpeg" || typ == "jpg" {
		mime = "image/jpeg"
	}
	result, err := json.Marshal(map[string]any{
		"data": base64.StdEncoding.EncodeToString(data),
		"mime": mime,
		"size": len(data),
	})
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.screenshot: encode result failed"}
	}
	return pluginabi.RPCResponse{ID: req.ID, Result: result}
}

// hostAPI serves host.api: call a raw adapter action on a selected bot and
// return the adapter API data JSON directly as the response result.
func (r *Runtime) hostAPI(req pluginabi.RPCRequest) pluginabi.RPCResponse {
	var m struct {
		Adapter string         `json:"adapter"`
		BotID   string         `json:"bot_id"`
		Action  string         `json:"action"`
		Params  map[string]any `json:"params"`
	}
	if err := json.Unmarshal(req.Payload, &m); err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: truncateHostError("host.api: invalid payload: "+err.Error(), 512)}
	}
	if strings.TrimSpace(m.Action) == "" {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.api: action is required"}
	}
	if m.Params == nil {
		m.Params = map[string]any{}
	}
	bot := r.findBot(m.Adapter, m.BotID)
	if bot == nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "bot not found"}
	}
	if bot.SendAPI == nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "bot does not support SendAPI"}
	}
	var raw any
	if err := bot.SendAPI(m.Action, m.Params, &raw); err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: truncateHostError("host.api: "+err.Error(), 512)}
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: truncateHostError("host.api: encode result failed: "+err.Error(), 512)}
	}
	if len(data) == 0 {
		data = json.RawMessage("null")
	}
	return pluginabi.RPCResponse{ID: req.ID, Result: data}
}

// hostRuntimeInfo serves host.runtimeInfo: a non-sensitive snapshot of runtime
// metadata for external plugins.
func (r *Runtime) hostRuntimeInfo(req pluginabi.RPCRequest) pluginabi.RPCResponse {
	bots := make([]map[string]any, 0)
	for _, b := range r.Bots() {
		if b == nil {
			continue
		}
		bots = append(bots, map[string]any{
			"bot_id":   b.ID,
			"adapter":  b.Adapter,
			"nickname": b.Nickname,
			"online":   b.Online,
		})
	}
	plugins := make([]map[string]any, 0)
	externalCount := 0
	for _, p := range r.pluginInfos() {
		if p.External {
			externalCount++
		}
		plugins = append(plugins, map[string]any{
			"name":     p.Name,
			"version":  p.Version,
			"external": p.External,
			"priority": p.Priority,
		})
	}
	adapters := core.ListAdapterDefinitions()
	sort.Strings(adapters)
	if adapters == nil {
		adapters = []string{}
	}
	owners := []any{}
	admins := []any{}
	r.mu.Lock()
	if r.cfg != nil {
		owners = append(owners, r.cfg.Owners...)
		admins = append(admins, r.cfg.Admins...)
	}
	r.mu.Unlock()
	info := struct {
		Version         string           `json:"version"`
		UptimeSeconds   float64          `json:"uptime_seconds"`
		StartedAt       int64            `json:"started_at"`
		Bots            []map[string]any `json:"bots"`
		Plugins         []map[string]any `json:"plugins"`
		PluginCount     int              `json:"plugin_count"`
		ExternalPlugins int              `json:"external_plugins"`
		Adapters        []string         `json:"adapters"`
		Owners          []any            `json:"owners"`
		Admins          []any            `json:"admins"`
	}{
		Version:         "wzai",
		UptimeSeconds:   time.Since(runtimeStart).Seconds(),
		StartedAt:       runtimeStart.Unix(),
		Bots:            bots,
		Plugins:         plugins,
		PluginCount:     len(plugins),
		ExternalPlugins: externalCount,
		Adapters:        adapters,
		Owners:          owners,
		Admins:          admins,
	}
	raw, err := json.Marshal(info)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.runtimeInfo: encode failed"}
	}
	return pluginabi.RPCResponse{ID: req.ID, Result: raw}
}

func truncateHostError(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

// externalConfig returns the per-plugin config map from `external.<name>.config`.
func (r *Runtime) externalConfig(name string) map[string]any {
	if r.cfg == nil || r.cfg.External == nil {
		return map[string]any{}
	}
	if ec, ok := r.cfg.External[name]; ok && ec.Config != nil {
		return ec.Config
	}
	return map[string]any{}
}

// decodeMessage accepts either a JSON string or a serialized core.Message.
func decodeMessage(raw json.RawMessage) (*core.Message, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return &core.Message{}, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return core.AsMessage(s), nil
	}
	var cm core.Message
	if err := json.Unmarshal(raw, &cm); err != nil {
		return nil, err
	}
	return &cm, nil
}

func (r *Runtime) findBot(adapter, botID string) *core.Bot {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b, ok := r.bots[adapter+":"+botID]; ok {
		return b
	}
	for _, b := range r.bots {
		if adapter == "" || b.Adapter == adapter {
			return b
		}
	}
	return nil
}

// serializeEvent produces a JSON-safe view of an event (no func fields).
func serializeEvent(ev *core.Event) map[string]any {
	m := map[string]any{
		"kind": ev.Kind, "type": ev.Type, "adapter": ev.Adapter,
		"bot_id": ev.BotID, "time": ev.Time,
		"message_type": ev.MessageType, "sub_type": ev.SubType,
		"user_id": ev.UserID, "group_id": ev.GroupID, "group_name": ev.GroupName,
		"message_id": ev.MessageID, "raw_message": ev.RawMessage,
		"notice_type": ev.NoticeType, "request_type": ev.RequestType,
		"operator_id": ev.OperatorID, "flag": ev.Flag, "comment": ev.Comment,
		"sender": ev.Sender, "is_to_me": ev.IsToMe, "at": ev.At,
		"quote_id": ev.QuoteID,
		"routes":   ev.Routes,
	}
	if ev.Message != nil {
		m["message"] = ev.Message
		m["text"] = ev.Message.Text()
	}
	return m
}

// reloadExternalPlugin reloads a loaded external plugin by name.
func (r *Runtime) reloadExternalPlugin(name string) error {
	r.pluginMu.Lock()
	entry, ok := r.plugins[name]
	r.pluginMu.Unlock()
	if !ok {
		return fmt.Errorf("plugin %q not loaded", name)
	}
	if entry.builtin {
		return fmt.Errorf("builtin plugin %q cannot be reloaded", name)
	}
	if r.externalDisabled(name) {
		return fmt.Errorf("plugin %q is disabled by config", name)
	}
	// Locate the exact library path before unloading the old instance so a
	// missing file leaves the currently loaded plugin untouched.
	dir := r.cfg.ExternalDir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(r.cwd, dir)
	}
	ext := pluginFileExt()
	path, found := lookupExternalPluginPath(r.cwd, name, dir, ext)
	if !found {
		return fmt.Errorf("plugin file for %q not found at exact path %s",
			name, filepath.Join(dir, name+ext))
	}
	if err := r.unloadPlugin(name); err != nil {
		return err
	}
	host := pluginhost.New(r.logger)
	handle, err := host.Load(path)
	if err != nil {
		observePluginPermissions(r.cwd, name, path, "plugin", nil,
			PluginPermissionStatusError, "reload load: "+err.Error())
		return err
	}
	info, err := handle.Register()
	if err != nil {
		handle.Unload()
		observePluginPermissions(r.cwd, name, path, "plugin", nil,
			PluginPermissionStatusError, "reload register: "+err.Error())
		return err
	}
	rememberExternalPluginPath(r.cwd, info.Name, path)
	if info.Name != name {
		rememberExternalPluginPath(r.cwd, info.Name, path)
	}
	outcome := r.applyPermissionsToHandle(info, handle)
	if len(outcome.Missing) > 0 {
		r.logger.Warn("external plugin awaiting permission approval on reload",
			"plugin", info.Name, "pending_permissions", outcome.Missing)
		observePluginPermissions(r.cwd, info.Name, path, "plugin", info.Permissions, "", "")
		handle.Unload()
		return fmt.Errorf("external plugin %s permission blocked: missing %s",
			info.Name, strings.Join(outcome.Missing, ", "))
	}
	wrapped := r.wrapExternalPluginWithPath(info, handle, path)
	if err := r.loadPlugin(wrapped, false, nil); err != nil {
		if !handle.Closed() {
			handle.Unload()
		}
		return err
	}
	return nil
}

func pluginFileExt() string {
	switch runtime.GOOS {
	case "windows":
		return ".dll"
	case "darwin":
		return ".dylib"
	default:
		return ".so"
	}
}
