package wzai

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
)

// loadExternalAdapters is retained for compatibility. The single scan in
// scanExternalPlugins now performs adapter registration, so this is a no-op.
// Deprecated: use scanExternalPlugins.
func (r *Runtime) loadExternalAdapters() {}

var (
	externalAdaptersMu         sync.Mutex
	externalAdaptersRegistered = map[string]map[string]bool{} // canonical cwd -> adapter name
)

func markExternalAdapterRegistered(cwd, name string) {
	key := canonicalCWD(cwd)
	externalAdaptersMu.Lock()
	if externalAdaptersRegistered[key] == nil {
		externalAdaptersRegistered[key] = map[string]bool{}
	}
	externalAdaptersRegistered[key][name] = true
	externalAdaptersMu.Unlock()
}

func isExternalAdapterRegistered(cwd, name string) bool {
	key := canonicalCWD(cwd)
	externalAdaptersMu.Lock()
	ok := externalAdaptersRegistered[key][name]
	externalAdaptersMu.Unlock()
	return ok
}

// pluginCaller serializes every plugin call for one loaded adapter handle.
// Native C/Go plugins may not be thread-safe, so validate/start/stop/send/api/
// instances/poll must not enter the library concurrently. The raw plugin call
// is made under mu; response envelope processing (which may dispatch events or
// invoke host callbacks that re-enter adapter.send) happens after mu is
// released, avoiding self-deadlock and blocking callbacks while locked.
type pluginCaller struct {
	handle *pluginhost.Handle
	mu     sync.Mutex
}

func newPluginCaller(h *pluginhost.Handle) *pluginCaller {
	return &pluginCaller{handle: h}
}

func (c *pluginCaller) invoke(method string, payload []byte) (json.RawMessage, error) {
	if c == nil || c.handle == nil {
		return nil, errors.New("adapter handle unavailable")
	}
	c.mu.Lock()
	raw, err := c.handle.CallPluginRaw(method, payload)
	c.mu.Unlock()
	return raw, err
}

func (c *pluginCaller) process(method string, raw json.RawMessage) (json.RawMessage, error) {
	if c == nil || c.handle == nil {
		return nil, errors.New("adapter handle unavailable")
	}
	return c.handle.ProcessPluginResponse(method, raw)
}

func (c *pluginCaller) call(method string, payload []byte) (json.RawMessage, error) {
	raw, err := c.invoke(method, payload)
	if err != nil {
		return nil, err
	}
	return c.process(method, raw)
}

// callWithin is like call but waits at most wait for the plugin mutex. It is
// used by Stop so a wedged/timed-out adapter.poll call cannot block teardown
// forever. ran reports whether the plugin lock was acquired and the method
// was actually invoked.
func (c *pluginCaller) callWithin(method string, payload []byte, wait time.Duration) (res json.RawMessage, err error, ran bool) {
	if c == nil || c.handle == nil {
		return nil, errors.New("adapter handle unavailable"), false
	}
	acquired := false
	if wait <= 0 {
		acquired = c.mu.TryLock()
	} else {
		deadline := time.Now().Add(wait)
		for {
			if c.mu.TryLock() {
				acquired = true
				break
			}
			if !time.Now().Before(deadline) {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	if !acquired {
		return nil, nil, false
	}
	raw, err := c.handle.CallPluginRaw(method, payload)
	c.mu.Unlock()
	if err != nil {
		return nil, err, true
	}
	processed, err := c.handle.ProcessPluginResponse(method, raw)
	return processed, err, true
}

// registerExternalAdapter wraps a dll Handle as a core.AdapterDefinition.
func (r *Runtime) registerExternalAdapter(info pluginhost.PluginInfo, handle *pluginhost.Handle) {
	r.registerExternalAdapterWithPath(info, handle, "")
}

func (r *Runtime) registerExternalAdapterWithPath(info pluginhost.PluginInfo, handle *pluginhost.Handle, path string) {
	outcome := r.applyPermissionsToHandle(info, handle)
	observePluginPermissions(r.cwd, info.Name, path, "adapter", info.Permissions, "", "")
	if outcome.StoreError != nil && r.logger != nil {
		r.logger.Warn("plugin permission store unreadable; failing closed",
			"adapter", info.Name, "err", outcome.StoreError)
	}
	if len(outcome.Missing) > 0 && r.logger != nil {
		r.logger.Warn("external adapter awaiting permission approval",
			"adapter", info.Name, "pending_permissions", outcome.Missing)
	}
	// All adapter instances and config validation for one handle share the same
	// caller so calls into the native library are globally serialized.
	caller := newPluginCaller(handle)
	def := core.AdapterDefinition{
		Name:       info.Name,
		Version:    info.Version,
		APIVersion: 1,
		ValidateConfig: func(raw map[string]any) error {
			payload, _ := json.Marshal(raw)
			res, err := caller.call(pluginabi.MethodAdapterValidate, payload)
			if err != nil {
				return err
			}
			var resp struct {
				Error string `json:"error"`
			}
			if len(res) > 0 {
				if json.Unmarshal(res, &resp) == nil && resp.Error != "" {
					return errors.New(resp.Error)
				}
			}
			return nil
		},
		Create: func(actx core.AdapterCreateContext) (core.Adapter, error) {
			return &externalAdapter{
				name:   info.Name,
				handle: handle,
				caller: caller,
				info:   info,
				owner:  r,
				cfg:    actx.Config,
				logger: actx.Logger,
			}, nil
		},
	}
	if len(info.Schema) > 0 {
		var schema core.AdapterSchema
		if err := json.Unmarshal(info.Schema, &schema); err == nil {
			def.Schema = &schema
		}
	}
	core.RegisterAdapter(def)
	markExternalAdapterRegistered(r.cwd, info.Name)
	if r != nil && handle != nil {
		// Release the handle when the runtime stops so bundle parent reference
		// counts reach zero once every derived adapter is unloaded. Unload is
		// idempotent, so explicit cleanup elsewhere stays safe.
		r.addStopHook(func() { handle.Unload() })
	}
	if r.logger != nil && len(outcome.Missing) == 0 {
		r.logger.Info("external adapter registered", "adapter", info.Name, "version", info.Version)
	}
}

const (
	defaultAdapterPollInterval = 50 * time.Millisecond
	defaultAdapterPollTimeout  = 2 * time.Second
	maxAdapterPollBackoff      = time.Second
	adapterStopCallWait        = 250 * time.Millisecond
)

// externalAdapter drives one loaded dll adapter instance.
type externalAdapter struct {
	name   string
	handle *pluginhost.Handle
	caller *pluginCaller
	info   pluginhost.PluginInfo
	owner  *Runtime
	cfg    map[string]any
	logger *slog.Logger

	actx *core.AdapterContext
	mu   sync.Mutex
	bots map[string]*core.Bot

	pollMu   sync.Mutex
	pollStop chan struct{}
	pollDone chan struct{}
}

func (a *externalAdapter) Name() string { return a.name }

func (a *externalAdapter) Start(actx *core.AdapterContext) error {
	if a.logger == nil {
		a.logger = slog.Default()
	}
	if a.caller == nil {
		a.caller = newPluginCaller(a.handle)
	}
	if a.owner != nil {
		outcome := a.owner.applyPermissionsToHandle(a.info, a.handle)
		path := ""
		if a.handle != nil {
			path = a.handle.Path()
		}
		observePluginPermissions(a.owner.cwd, a.name, path, "adapter", a.info.Permissions, "", "")
		if outcome.StoreError != nil {
			a.logger.Warn("plugin permission store unreadable; failing closed",
				"adapter", a.name, "err", outcome.StoreError)
		}
		if len(outcome.Missing) > 0 {
			a.logger.Warn("external adapter blocked by permissions",
				"adapter", a.name, "pending_permissions", outcome.Missing)
			return fmt.Errorf("external adapter %s permission blocked: missing %s",
				a.name, strings.Join(outcome.Missing, ", "))
		}
	}
	a.stopPoll()
	a.actx = actx
	a.mu.Lock()
	a.bots = map[string]*core.Bot{}
	a.mu.Unlock()

	// Install the host-call handler before adapter.start: the plugin may
	// answer with a batched "host" array (e.g. adapter.emit bot_connected)
	// that ProcessPluginResponse serves synchronously while parsing the
	// response.
	a.handle.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		switch req.Method {
		case pluginabi.MethodHostLog:
			var m struct {
				Level string `json:"level"`
				Msg   string `json:"msg"`
			}
			_ = json.Unmarshal(req.Payload, &m)
			a.logWithLevel(m.Level, "[ext-adapter] "+m.Msg)
			return pluginabi.RPCResponse{ID: req.ID}
		case pluginabi.MethodAdapterEmit:
			a.handleEmit(req.Payload)
			return pluginabi.RPCResponse{ID: req.ID}
		}
		return pluginabi.RPCResponse{ID: req.ID, Error: "unknown method: " + req.Method}
	})

	payload, _ := json.Marshal(a.cfg)
	res, err := a.caller.call(pluginabi.MethodAdapterStart, payload)
	if err != nil {
		return err
	}
	// CallPlugin already converts envelope errors, but keep tolerating
	// direct {"error":...} responses from older plugins.
	var resp struct {
		Error string `json:"error"`
	}
	if len(res) > 0 {
		if json.Unmarshal(res, &resp) == nil && resp.Error != "" {
			return errors.New(resp.Error)
		}
	}
	// Start response host calls have been processed by caller.call above;
	// only now start draining asynchronous adapter.poll host calls.
	a.startPoll()
	return nil
}

func (a *externalAdapter) Stop(reason string) error {
	// Stop and wait for the poll goroutine before adapter.stop so poll never
	// races with stop/teardown or accesses the handle after it is unloaded.
	a.stopPoll()
	if a.caller != nil && a.handle != nil && !a.handle.Closed() {
		payload, _ := json.Marshal(map[string]any{"reason": reason})
		_, err, ran := a.caller.callWithin(pluginabi.MethodAdapterStop, payload, adapterStopCallWait)
		if !ran {
			if a.logger != nil {
				a.logger.Warn("external adapter stop skipped: plugin call still in flight",
					"adapter", a.name)
			}
		} else if err != nil && a.logger != nil {
			a.logger.Warn("external adapter stop failed", "adapter", a.name, "err", err)
		}
	}
	a.mu.Lock()
	bots := make([]*core.Bot, 0, len(a.bots))
	for _, b := range a.bots {
		bots = append(bots, b)
	}
	a.bots = map[string]*core.Bot{}
	a.mu.Unlock()
	if a.actx != nil {
		for _, b := range bots {
			a.actx.EmitBotDisconnected(b, reason)
		}
	}
	return nil
}

func (a *externalAdapter) stopPoll() {
	a.pollMu.Lock()
	stop := a.pollStop
	done := a.pollDone
	a.pollStop = nil
	a.pollDone = nil
	a.pollMu.Unlock()
	if stop != nil {
		close(stop)
	}
	if done != nil {
		<-done
	}
}

func (a *externalAdapter) startPoll() {
	interval, enabled := a.pollInterval()
	if !enabled {
		return
	}
	timeout := a.pollTimeout()
	stop := make(chan struct{})
	done := make(chan struct{})
	a.pollMu.Lock()
	a.pollStop = stop
	a.pollDone = done
	a.pollMu.Unlock()
	go a.pollLoop(interval, timeout, stop, done)
}

type adapterPollResult struct {
	raw json.RawMessage
	err error
}

func (a *externalAdapter) pollLoop(interval, timeout time.Duration, stop <-chan struct{}, done chan struct{}) {
	defer close(done)
	consecutive := 0
	lastErr := ""
	wait := interval
	for {
		if a.handle == nil || a.handle.Closed() {
			return
		}
		timer := time.NewTimer(wait)
		select {
		case <-stop:
			stopTimer(timer)
			return
		case <-timer.C:
		}
		if a.handle == nil || a.handle.Closed() {
			return
		}
		// The raw plugin call runs in its own goroutine only so a stuck
		// native call can be timed out without blocking the poll loop. The
		// response envelope is served by this goroutine after the call
		// returns, so no host callbacks run after the loop exits.
		resCh := make(chan adapterPollResult, 1)
		go func() {
			raw, err := a.caller.invoke(pluginabi.MethodAdapterPoll, []byte(`{}`))
			resCh <- adapterPollResult{raw: raw, err: err}
		}()
		callTimer := time.NewTimer(timeout)
		var result adapterPollResult
		select {
		case <-stop:
			stopTimer(callTimer)
			return
		case <-callTimer.C:
			if a.logger != nil {
				a.logger.Warn("external adapter poll timed out; stopping poll loop",
					"adapter", a.name, "timeout", timeout)
			}
			return
		case result = <-resCh:
			stopTimer(callTimer)
		}
		var err error
		var pollRes json.RawMessage
		if result.err != nil {
			err = result.err
		} else {
			pollRes, err = a.caller.process(pluginabi.MethodAdapterPoll, result.raw)
		}
		if err == nil && isPollUnsupportedResult(pollRes) {
			if a.logger != nil {
				a.logger.Debug("external adapter adapter.poll reported unsupported; polling disabled",
					"adapter", a.name, "result", strings.TrimSpace(string(pollRes)))
			}
			return
		}
		if err != nil {
			if isPollTerminalError(err) {
				if a.logger != nil {
					a.logger.Debug("external adapter adapter.poll unsupported; polling disabled",
						"adapter", a.name, "err", err)
				}
				return
			}
			consecutive++
			msg := err.Error()
			if consecutive == 1 || msg != lastErr {
				if a.logger != nil {
					a.logger.Warn("external adapter poll failed", "adapter", a.name, "err", err)
				}
			} else if a.logger != nil {
				a.logger.Debug("external adapter poll failed again",
					"adapter", a.name, "err", err, "consecutive", consecutive)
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

func stopTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func adapterPollBackoff(base time.Duration, consecutive int) time.Duration {
	if base <= 0 {
		base = defaultAdapterPollInterval
	}
	if base > maxAdapterPollBackoff {
		return base
	}
	shift := consecutive - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 4 {
		shift = 4
	}
	d := base * time.Duration(1<<shift)
	if d > maxAdapterPollBackoff {
		d = maxAdapterPollBackoff
	}
	return d
}

var pollUnsupportedNeedles = []string{
	"unsupported", "not supported", "unknown method", "method not found",
	"no such method", "not implemented", "unimplemented",
}

func isPollTerminalError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, needle := range pollUnsupportedNeedles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	// A closed handle or missing native library is also terminal for polling.
	return strings.Contains(s, "plugin closed") || strings.Contains(s, "no native library")
}

func isPollUnsupportedResult(res json.RawMessage) bool {
	s := strings.TrimSpace(string(res))
	if s == "" {
		return false
	}
	var str string
	if json.Unmarshal(res, &str) == nil {
		s = strings.TrimSpace(str)
	}
	lower := strings.ToLower(s)
	for _, needle := range pollUnsupportedNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func (a *externalAdapter) pollInterval() (time.Duration, bool) {
	return pluginPollIntervalFromConfig(a.cfg)
}

func (a *externalAdapter) pollTimeout() time.Duration {
	return pluginPollTimeoutFromConfig(a.cfg)
}

// pluginPollIntervalFromConfig resolves the poll interval for an external
// plugin/adapter config map. Default 50ms; poll/poll_enabled/enable_poll false
// or a non-positive interval disables polling.
func pluginPollIntervalFromConfig(cfg map[string]any) (time.Duration, bool) {
	if !adapterPollEnabled(cfg) {
		return 0, false
	}
	if v, ok := lookupConfigValue(cfg, "poll_interval_ms"); ok {
		if d, ok := parseConfigDuration(v); ok {
			if d <= 0 {
				return 0, false
			}
			if d < time.Millisecond {
				d = time.Millisecond
			}
			return d, true
		}
	}
	if v, ok := lookupConfigValue(cfg, "poll_interval"); ok {
		if d, ok := parseConfigDuration(v); ok {
			if d <= 0 {
				return 0, false
			}
			if d < time.Millisecond {
				d = time.Millisecond
			}
			return d, true
		}
	}
	return defaultAdapterPollInterval, true
}

func pluginPollTimeoutFromConfig(cfg map[string]any) time.Duration {
	for _, key := range []string{"poll_timeout_ms", "poll_timeout"} {
		if v, ok := lookupConfigValue(cfg, key); ok {
			if d, ok := parseConfigDuration(v); ok && d > 0 {
				if d < time.Millisecond {
					d = time.Millisecond
				}
				return d
			}
		}
	}
	return defaultAdapterPollTimeout
}

func adapterPollEnabled(cfg map[string]any) bool {
	for _, key := range []string{"poll", "poll_enabled", "enable_poll"} {
		if v, ok := lookupConfigValue(cfg, key); ok {
			if b, ok := asBool(v); ok && !b {
				return false
			}
		}
	}
	return true
}

func lookupConfigValue(cfg map[string]any, key string) (any, bool) {
	if cfg == nil {
		return nil, false
	}
	v, ok := cfg[key]
	return v, ok
}

func parseConfigDuration(v any) (time.Duration, bool) {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		if d, err := time.ParseDuration(s); err == nil {
			return d, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return time.Duration(f * float64(time.Millisecond)), true
		}
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return time.Duration(f * float64(time.Millisecond)), true
		}
	case int:
		return time.Duration(x) * time.Millisecond, true
	case int32:
		return time.Duration(x) * time.Millisecond, true
	case int64:
		return time.Duration(x) * time.Millisecond, true
	case uint:
		return time.Duration(x) * time.Millisecond, true
	case uint32:
		return time.Duration(x) * time.Millisecond, true
	case uint64:
		return time.Duration(x) * time.Millisecond, true
	case float32:
		return time.Duration(float64(x) * float64(time.Millisecond)), true
	case float64:
		return time.Duration(x * float64(time.Millisecond)), true
	}
	return 0, false
}

// Instances implements core.InstanceReporter.
func (a *externalAdapter) Instances() []core.AdapterInstanceInfo {
	if a.caller == nil {
		return nil
	}
	res, err := a.caller.call(pluginabi.MethodAdapterInstances, nil)
	if err != nil || len(res) == 0 {
		return nil
	}
	var out []core.AdapterInstanceInfo
	if json.Unmarshal(res, &out) == nil {
		return out
	}
	// Tolerate a wrapped {"result":[...]} response if a plugin sends one
	// explicitly without going through the result unwrapping path.
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(res, &env) == nil && len(env.Result) > 0 {
		if json.Unmarshal(env.Result, &out) == nil {
			return out
		}
	}
	return nil
}

func (a *externalAdapter) logWithLevel(level, msg string) {
	logger := a.logger
	if logger == nil {
		logger = slog.Default()
	}
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		logger.Debug(msg, "adapter", a.name)
	case "warn", "warning":
		logger.Warn(msg, "adapter", a.name)
	case "error", "err":
		logger.Error(msg, "adapter", a.name)
	default:
		logger.Info(msg, "adapter", a.name)
	}
}

// handleEmit handles one plugin -> host adapter.emit payload.
// Actions: bot_connected | bot_disconnected | event | log.
func (a *externalAdapter) handleEmit(payload json.RawMessage) {
	p, err := decodeJSONMap(payload)
	if err != nil || p == nil {
		return
	}
	action := firstString(p, "action")
	switch action {
	case "bot_connected":
		botID := firstString(p, "bot_id", "uin", "self_id", "id")
		bot := &core.Bot{
			ID:       botID,
			Adapter:  a.name,
			Nickname: firstString(p, "nickname", "name"),
			Online:   true,
		}
		bot.SendMessage = func(target core.MessageTarget, m *core.Message) (*core.SentMessage, error) {
			req, _ := json.Marshal(map[string]any{
				"bot_id": botID, "target": target, "message": m,
			})
			res, err := a.caller.call(pluginabi.MethodAdapterSend, req)
			if err != nil {
				return nil, err
			}
			var out core.SentMessage
			var resp struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(res, &resp) == nil && resp.Error != "" {
				return nil, errors.New(resp.Error)
			}
			if len(res) > 0 {
				_ = json.Unmarshal(res, &out)
			}
			return &out, nil
		}
		bot.SendAPI = func(action string, params map[string]any, out any) error {
			req, _ := json.Marshal(map[string]any{
				"bot_id": botID, "action": action, "params": params,
			})
			res, err := a.caller.call(pluginabi.MethodAdapterAPI, req)
			if err != nil {
				return err
			}
			if len(res) > 0 {
				// Keep protocol errors from {"error":...}-style responses even
				// if CallPlugin did not unwrap them.
				var resp struct {
					Error string `json:"error"`
				}
				if json.Unmarshal(res, &resp) == nil && resp.Error != "" {
					return errors.New(resp.Error)
				}
				if out != nil {
					return json.Unmarshal(res, out)
				}
			}
			return nil
		}
		a.mu.Lock()
		if a.bots == nil {
			a.bots = map[string]*core.Bot{}
		}
		a.bots[bot.ID] = bot
		a.mu.Unlock()
		if a.actx != nil {
			a.actx.RegisterBot(bot)
		}
	case "bot_disconnected":
		botID := firstString(p, "bot_id", "uin", "self_id", "id")
		reason := firstString(p, "reason")
		a.mu.Lock()
		bot, ok := a.bots[botID]
		if ok {
			delete(a.bots, botID)
		}
		a.mu.Unlock()
		if ok && a.actx != nil {
			a.actx.EmitBotDisconnected(bot, reason)
		}
	case "event":
		var m map[string]any
		switch ev := p["event"].(type) {
		case map[string]any:
			m = ev
		case string:
			if decoded, err := decodeJSONMap([]byte(ev)); err == nil {
				m = decoded
			}
		}
		if m == nil {
			// Tolerate flattened payloads: {"action":"event","kind":"message",...}
			m = make(map[string]any, len(p))
			for k, v := range p {
				if k == "action" {
					continue
				}
				m[k] = v
			}
		} else if firstString(m, "bot_id", "self_id") == "" {
			if botID := firstString(p, "bot_id", "self_id"); botID != "" {
				m["bot_id"] = botID
			}
		}
		a.dispatchEvent(m)
	case "log":
		a.logWithLevel(firstString(p, "level"), "[ext-adapter] "+firstString(p, "msg", "message", "text"))
	}
}

func decodeJSONMap(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint:
		return strconv.FormatUint(uint64(x), 10)
	case uint32:
		return strconv.FormatUint(uint64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case nil:
		return ""
	}
	return ""
}

func valueString(v any) string {
	switch v.(type) {
	case map[string]any, []any:
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
		return ""
	}
	return asString(v)
}

func firstString(vals map[string]any, keys ...string) string {
	if vals == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := vals[k]; ok {
			if s := asString(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func firstStringIn(vals map[string]string, keys ...string) string {
	if vals == nil {
		return ""
	}
	for _, k := range keys {
		if s := strings.TrimSpace(vals[k]); s != "" {
			return s
		}
	}
	return ""
}

func asBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off", "":
			return false, true
		}
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i != 0, true
		}
	case float64:
		return x != 0, true
	case int:
		return x != 0, true
	case int64:
		return x != 0, true
	}
	return false, false
}

func parseInt64Value(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return int64(f)
		}
	case string:
		s := strings.TrimSpace(x)
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(f)
		}
	case float64:
		return int64(x)
	case float32:
		return int64(x)
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case uint:
		return int64(x)
	case uint64:
		return int64(x)
	}
	return 0
}

func normalizeGroupRole(s string) string {
	r := strings.ToLower(strings.TrimSpace(s))
	switch r {
	case "owner", "group_owner", "groupowner", "creator", "群主":
		return "owner"
	case "admin", "administrator", "group_admin", "groupadmin", "管理员", "群管理员":
		return "admin"
	case "member", "normal", "群员", "普通成员":
		return "member"
	case "":
		return ""
	default:
		return r
	}
}

func normalizeUnixSeconds(ts int64) int64 {
	if ts <= 0 {
		return ts
	}
	for i := 0; i < 3 && ts > 100_000_000_000; i++ {
		ts /= 1000
	}
	return ts
}

func parseEventTimeValue(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		return parseEventTimeString(x.String())
	case string:
		return parseEventTimeString(x)
	case float64:
		return normalizeUnixSeconds(int64(x))
	case float32:
		return normalizeUnixSeconds(int64(x))
	case int:
		return normalizeUnixSeconds(int64(x))
	case int32:
		return normalizeUnixSeconds(int64(x))
	case int64:
		return normalizeUnixSeconds(x)
	case uint:
		return normalizeUnixSeconds(int64(x))
	case uint64:
		return normalizeUnixSeconds(int64(x))
	}
	return 0
}

func parseEventTimeString(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return normalizeUnixSeconds(i)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return normalizeUnixSeconds(int64(f))
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix()
	}
	return 0
}

func parseAttachmentValue(v any) *core.Attachment {
	switch x := v.(type) {
	case *core.Attachment:
		if x == nil {
			return nil
		}
		cp := *x
		return &cp
	case core.Attachment:
		cp := x
		return &cp
	case map[string]any:
		a := &core.Attachment{
			ID:   firstString(x, "id", "file_id", "fileId"),
			URL:  firstString(x, "url", "file_url"),
			File: firstString(x, "file", "path"),
			Mime: firstString(x, "mime", "mime_type"),
			Name: firstString(x, "name", "file_name", "filename"),
			Size: parseInt64Value(x["size"]),
		}
		if a.ID == "" && a.URL == "" && a.File == "" && a.Name == "" && a.Mime == "" && a.Size == 0 {
			return nil
		}
		return a
	}
	return nil
}

func attachmentFromSegmentData(typ string, data map[string]string) *core.Attachment {
	switch typ {
	case "image", "file", "record", "video", "audio":
	default:
		return nil
	}
	id := firstStringIn(data, "id", "file_id", "fileId")
	url := firstStringIn(data, "url", "file_url")
	file := firstStringIn(data, "file", "path")
	name := firstStringIn(data, "name", "file_name", "filename", "summary")
	mime := firstStringIn(data, "mime", "mime_type")
	size := parseInt64Value(firstStringIn(data, "size", "file_size"))
	if id == "" {
		id = firstStringIn(data, "file", "id")
	}
	if id == "" && url == "" && file == "" && name == "" && mime == "" && size == 0 {
		return nil
	}
	return &core.Attachment{ID: id, URL: url, File: file, Mime: mime, Name: name, Size: size}
}

func parseSegmentItem(v any) (core.Segment, bool) {
	switch x := v.(type) {
	case core.Segment:
		if strings.TrimSpace(x.Type) == "" {
			return core.Segment{}, false
		}
		cp := x
		if cp.Data == nil {
			cp.Data = map[string]string{}
		} else {
			d := make(map[string]string, len(cp.Data))
			for k, val := range cp.Data {
				d[k] = val
			}
			cp.Data = d
		}
		normalizeSegment(&cp)
		return cp, true
	case map[string]any:
		typ := strings.TrimSpace(firstString(x, "type"))
		if typ == "" {
			return core.Segment{}, false
		}
		data := map[string]string{}
		if d, exists := x["data"]; exists && d != nil {
			switch dm := d.(type) {
			case map[string]any:
				for k, val := range dm {
					if val == nil {
						continue
					}
					data[k] = valueString(val)
				}
			case map[string]string:
				for k, val := range dm {
					data[k] = val
				}
			}
		}
		for k, val := range x {
			if k == "type" || k == "data" || k == "attachment" {
				continue
			}
			if _, exists := data[k]; exists {
				continue
			}
			switch val.(type) {
			case map[string]any, []any:
				continue
			}
			data[k] = valueString(val)
		}
		seg := core.Segment{Type: typ, Data: data}
		if av, exists := x["attachment"]; exists {
			seg.Attach = parseAttachmentValue(av)
		}
		normalizeSegment(&seg)
		return seg, true
	}
	return core.Segment{}, false
}

func normalizeSegment(seg *core.Segment) {
	if seg == nil {
		return
	}
	if seg.Data == nil {
		seg.Data = map[string]string{}
	}
	switch seg.Type {
	case "mention":
		seg.Type = "at"
	case "picture":
		seg.Type = "image"
	}
	switch seg.Type {
	case "text":
		if seg.Data["text"] == "" {
			if _, ok := seg.Data["text"]; !ok {
				if content := firstStringIn(seg.Data, "content"); content != "" {
					seg.Data["text"] = content
				}
			}
		}
	case "at":
		if seg.Data["qq"] == "" {
			seg.Data["qq"] = firstStringIn(seg.Data, "qq", "user_id", "uin", "uid", "id")
		}
	case "reply":
		if seg.Data["id"] == "" {
			seg.Data["id"] = firstStringIn(seg.Data, "id", "message_id", "msg_id", "seq", "sequence")
		}
		if seg.Data["id"] != "" && seg.Data["seq"] == "" {
			seg.Data["seq"] = seg.Data["id"]
		}
	}
	if seg.Attach == nil {
		seg.Attach = attachmentFromSegmentData(seg.Type, seg.Data)
	}
	if seg.Attach != nil {
		a := seg.Attach
		if seg.Data["file"] == "" {
			switch {
			case a.File != "":
				seg.Data["file"] = a.File
			case a.URL != "":
				seg.Data["file"] = a.URL
			case a.ID != "":
				seg.Data["file"] = a.ID
			}
		}
		if seg.Data["url"] == "" && a.URL != "" {
			seg.Data["url"] = a.URL
		}
		if seg.Data["id"] == "" && a.ID != "" {
			seg.Data["id"] = a.ID
		}
		if seg.Data["name"] == "" && a.Name != "" {
			seg.Data["name"] = a.Name
		}
		if seg.Data["mime"] == "" && a.Mime != "" {
			seg.Data["mime"] = a.Mime
		}
		if seg.Data["size"] == "" && a.Size > 0 {
			seg.Data["size"] = strconv.FormatInt(a.Size, 10)
		}
	}
}

func parseSegmentsValue(v any) []core.Segment {
	switch x := v.(type) {
	case []core.Segment:
		out := make([]core.Segment, 0, len(x))
		for _, seg := range x {
			if cp, ok := parseSegmentItem(seg); ok {
				out = append(out, cp)
			}
		}
		return out
	case []any:
		out := make([]core.Segment, 0, len(x))
		for _, item := range x {
			if seg, ok := parseSegmentItem(item); ok {
				out = append(out, seg)
			}
		}
		return out
	case []map[string]any:
		out := make([]core.Segment, 0, len(x))
		for _, item := range x {
			if seg, ok := parseSegmentItem(item); ok {
				out = append(out, seg)
			}
		}
		return out
	}
	return nil
}

func parseEventMessage(m map[string]any) ([]core.Segment, string) {
	rawMsg := firstString(m, "raw_message")
	var segs []core.Segment
	if v, ok := m["segments"]; ok {
		segs = parseSegmentsValue(v)
	}
	if len(segs) == 0 {
		if v, ok := m["message"]; ok {
			switch x := v.(type) {
			case string:
				if rawMsg == "" {
					rawMsg = x
				}
			default:
				segs = parseSegmentsValue(x)
				if mm, ok := x.(map[string]any); ok {
					if rawMsg == "" {
						rawMsg = firstString(mm, "raw_message", "raw")
					}
					if s, ok := mm["segments"]; ok && len(segs) == 0 {
						segs = parseSegmentsValue(s)
					}
					if len(segs) == 0 {
						if seg, ok := parseSegmentItem(mm); ok {
							segs = []core.Segment{seg}
						}
					}
				}
			}
		}
	}
	if rawMsg == "" && len(segs) > 0 {
		rawMsg = core.AsMessage(segs).String()
	}
	if rawMsg == "" {
		rawMsg = firstString(m, "text")
	}
	return segs, rawMsg
}

func collectMentionIDs(v any, add func(string)) {
	switch x := v.(type) {
	case string:
		for _, part := range strings.Split(x, ",") {
			if s := strings.TrimSpace(part); s != "" {
				add(s)
			}
		}
	case []any:
		for _, item := range x {
			collectMentionIDs(item, add)
		}
	case []string:
		for _, item := range x {
			collectMentionIDs(item, add)
		}
	case map[string]any:
		if target := firstString(x, "qq", "user_id", "uid", "id", "uin"); target != "" {
			add(target)
			return
		}
		if all, ok := asBool(x["all"]); ok && all {
			add("all")
		}
	default:
		if s := asString(x); s != "" {
			add(s)
		}
	}
}

// dispatchEvent builds a core.Event from the JSON emitted by an external adapter.
func (a *externalAdapter) dispatchEvent(m map[string]any) {
	if m == nil {
		return
	}
	kind := strings.TrimSpace(firstString(m, "kind", "post_type"))
	if kind == "message_sent" {
		kind = core.KindMessage
	}
	if kind == "" {
		kind = core.KindMessage
	}
	msgType := strings.TrimSpace(firstString(m, "message_type"))
	subType := strings.TrimSpace(firstString(m, "sub_type"))
	groupID := firstString(m, "group_id", "group")
	if groupID == "0" {
		groupID = ""
	}
	groupName := firstString(m, "group_name")
	userID := firstString(m, "user_id", "uid")
	botID := firstString(m, "bot_id", "self_id")
	if msgType == "" && kind == core.KindMessage {
		if groupID != "" {
			msgType = "group"
		} else {
			msgType = "private"
		}
	}

	var senderMap map[string]any
	if s, ok := m["sender"].(map[string]any); ok {
		senderMap = s
	}
	senderUserID := firstString(senderMap, "user_id", "uid", "id", "qq")
	if senderUserID == "" {
		senderUserID = userID
	}
	if userID == "" {
		userID = senderUserID
	}
	nickname := firstString(senderMap, "nickname", "name", "nick")
	if nickname == "" {
		nickname = firstString(m, "nickname", "name", "sender_nickname")
	}
	card := firstString(senderMap, "card", "group_card", "groupCard")
	if card == "" {
		card = firstString(m, "card", "sender_card")
	}
	roleRaw := firstString(senderMap, "role", "member_role", "group_role")
	if roleRaw == "" {
		roleRaw = firstString(m, "role", "member_role", "group_role")
	}
	role := normalizeGroupRole(roleRaw)
	sender := core.SenderInfo{
		UserID:   senderUserID,
		Nickname: nickname,
		Card:     card,
		Role:     role,
	}

	segs, rawMsg := parseEventMessage(m)
	var msg *core.Message
	if len(segs) > 0 {
		msg = &core.Message{Segments: segs, Raw: rawMsg}
	} else if rawMsg != "" {
		msg = core.AsMessage(rawMsg)
	}

	at := make([]string, 0, 4)
	seenAt := map[string]bool{}
	addAt := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seenAt[id] {
			return
		}
		seenAt[id] = true
		at = append(at, id)
	}
	for _, s := range segs {
		if s.Type != "at" {
			continue
		}
		addAt(firstStringIn(s.Data, "qq", "user_id", "uin"))
	}
	if v, ok := m["at"]; ok {
		collectMentionIDs(v, addAt)
	}
	isToMe := false
	if v, ok := m["is_to_me"]; ok {
		if b, ok := asBool(v); ok {
			isToMe = b
		}
	}
	if !isToMe {
		if v, ok := m["to_me"]; ok {
			if b, ok := asBool(v); ok {
				isToMe = b
			}
		}
	}
	if v, ok := m["mentioned"]; ok {
		switch x := v.(type) {
		case bool:
			if x {
				isToMe = true
			}
		case string:
			s := strings.TrimSpace(x)
			switch strings.ToLower(s) {
			case "true":
				isToMe = true
			case "false", "":
			default:
				collectMentionIDs(s, addAt)
			}
		case map[string]any:
			if target := firstString(x, "qq", "user_id", "uid", "id", "uin"); target != "" {
				addAt(target)
			}
			if b, ok := asBool(x["bot"]); ok && b {
				isToMe = true
			}
			if b, ok := asBool(x["all"]); ok && b {
				addAt("all")
			}
			for _, k := range []string{"users", "user_ids", "ids", "at", "list", "mentions"} {
				if ids, ok := x[k]; ok {
					collectMentionIDs(ids, addAt)
				}
			}
		default:
			collectMentionIDs(x, addAt)
		}
	}
	if !isToMe && botID != "" {
		for _, target := range at {
			if target == botID {
				isToMe = true
				break
			}
		}
	}

	quoteID := firstString(m, "quote_id", "reply_id")
	if quoteID == "" {
		for _, s := range segs {
			if s.Type == "reply" {
				quoteID = firstStringIn(s.Data, "id", "message_id", "msg_id", "seq")
				if quoteID != "" {
					break
				}
			}
		}
	}

	noticeType := firstString(m, "notice_type")
	requestType := firstString(m, "request_type")
	metaType := firstString(m, "meta_event_type")
	messageID := firstString(m, "message_id", "message_seq", "msg_id")
	timeI := parseEventTimeValue(m["time"])
	if _, ok := m["time"]; !ok {
		timeI = parseEventTimeValue(m["timestamp"])
	}

	evType := firstString(m, "type")
	if evType == "" {
		switch kind {
		case core.KindMessage:
			if msgType != "" {
				evType = "message." + msgType
			} else {
				evType = kind
			}
		case core.KindNotice:
			evType = joinNonEmpty(".", "notice", noticeType, subType)
		case core.KindRequest:
			evType = joinNonEmpty(".", "request", requestType, subType)
		case core.KindMeta:
			evType = joinNonEmpty(".", "meta_event", metaType)
		default:
			evType = kind
		}
	}

	a.mu.Lock()
	var bot *core.Bot
	if botID != "" {
		bot = a.bots[botID]
	}
	a.mu.Unlock()

	ev := &core.Event{
		Kind:        kind,
		Type:        evType,
		Routes:      core.BuildRoutes(a.name, splitDot(evType)...),
		Adapter:     a.name,
		BotID:       botID,
		Bot:         bot,
		Time:        timeI,
		Raw:         m,
		MessageType: msgType,
		SubType:     subType,
		UserID:      userID,
		GroupID:     groupID,
		GroupName:   groupName,
		MessageID:   messageID,
		RawMessage:  rawMsg,
		QuoteID:     quoteID,
		Sender:      sender,
		Message:     msg,
		IsToMe:      isToMe,
		At:          at,
		NoticeType:  noticeType,
		RequestType: requestType,
		OperatorID:  firstString(m, "operator_id", "operator"),
		Flag:        firstString(m, "flag"),
		Comment:     firstString(m, "comment"),
		MetaType:    metaType,
	}
	if a.actx != nil {
		a.actx.Dispatch(ev)
	}
}

func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

func splitDot(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '.' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	return out
}
