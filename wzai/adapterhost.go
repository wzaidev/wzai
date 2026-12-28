package wzai

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"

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

// registerExternalAdapter wraps a dll Handle as a core.AdapterDefinition.
func (r *Runtime) registerExternalAdapter(info pluginhost.PluginInfo, handle *pluginhost.Handle) {
	outcome := r.applyPermissionsToHandle(info, handle)
	observePluginPermissions(r.cwd, info.Name, "", "adapter", info.Permissions, "", "")
	if outcome.StoreError != nil && r.logger != nil {
		r.logger.Warn("plugin permission store unreadable; failing closed",
			"adapter", info.Name, "err", outcome.StoreError)
	}
	if len(outcome.Missing) > 0 && r.logger != nil {
		r.logger.Warn("external adapter awaiting permission approval",
			"adapter", info.Name, "pending_permissions", outcome.Missing)
	}
	def := core.AdapterDefinition{
		Name:       info.Name,
		Version:    info.Version,
		APIVersion: 1,
		ValidateConfig: func(raw map[string]any) error {
			payload, _ := json.Marshal(raw)
			res, err := handle.CallPlugin(pluginabi.MethodAdapterValidate, payload)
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
	if r.logger != nil && len(outcome.Missing) == 0 {
		r.logger.Info("external adapter registered", "adapter", info.Name, "version", info.Version)
	}
}

// externalAdapter drives one loaded dll adapter instance.
type externalAdapter struct {
	name   string
	handle *pluginhost.Handle
	info   pluginhost.PluginInfo
	owner  *Runtime
	cfg    map[string]any
	logger *slog.Logger

	actx *core.AdapterContext
	mu   sync.Mutex
	bots map[string]*core.Bot
}

func (a *externalAdapter) Name() string { return a.name }

func (a *externalAdapter) Start(actx *core.AdapterContext) error {
	if a.logger == nil {
		a.logger = slog.Default()
	}
	if a.owner != nil {
		outcome := a.owner.applyPermissionsToHandle(a.info, a.handle)
		observePluginPermissions(a.owner.cwd, a.name, "", "adapter", a.info.Permissions, "", "")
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
	a.actx = actx
	a.mu.Lock()
	a.bots = map[string]*core.Bot{}
	a.mu.Unlock()

	// Install the host-call handler before adapter.start: the plugin may
	// answer with a batched "host" array (e.g. adapter.emit bot_connected)
	// that Handle.callPlugin serves synchronously while parsing the response.
	a.handle.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		switch req.Method {
		case pluginabi.MethodHostLog:
			var m struct {
				Level string `json:"level"`
				Msg   string `json:"msg"`
			}
			json.Unmarshal(req.Payload, &m)
			a.logger.Info("[ext-adapter] "+m.Msg, "adapter", a.name)
			return pluginabi.RPCResponse{ID: req.ID}
		case pluginabi.MethodAdapterEmit:
			a.handleEmit(req.Payload)
			return pluginabi.RPCResponse{ID: req.ID}
		}
		return pluginabi.RPCResponse{ID: req.ID, Error: "unknown method: " + req.Method}
	})

	payload, _ := json.Marshal(a.cfg)
	res, err := a.handle.CallPlugin(pluginabi.MethodAdapterStart, payload)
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
	return nil
}

func (a *externalAdapter) Stop(reason string) error {
	payload, _ := json.Marshal(map[string]any{"reason": reason})
	if _, err := a.handle.CallPlugin(pluginabi.MethodAdapterStop, payload); err != nil && a.logger != nil {
		a.logger.Warn("external adapter stop failed", "adapter", a.name, "err", err)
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

// Instances implements core.InstanceReporter.
func (a *externalAdapter) Instances() []core.AdapterInstanceInfo {
	res, err := a.handle.CallPlugin(pluginabi.MethodAdapterInstances, nil)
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

// adapterEmitPayload is the plugin -> host adapter.emit payload.
type adapterEmitPayload struct {
	Action   string          `json:"action"` // bot_connected | bot_disconnected | event | log
	BotID    string          `json:"bot_id,omitempty"`
	Nickname string          `json:"nickname,omitempty"`
	Uin      json.RawMessage `json:"uin,omitempty"`
	Reason   string          `json:"reason,omitempty"`
	Msg      string          `json:"msg,omitempty"`
	Event    json.RawMessage `json:"event,omitempty"`
}

func (a *externalAdapter) handleEmit(payload json.RawMessage) {
	var p adapterEmitPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return
	}
	switch p.Action {
	case "bot_connected":
		bot := &core.Bot{
			ID:       p.BotID,
			Adapter:  a.name,
			Nickname: p.Nickname,
			Online:   true,
		}
		botID := bot.ID
		bot.SendMessage = func(target core.MessageTarget, m *core.Message) (*core.SentMessage, error) {
			req, _ := json.Marshal(map[string]any{
				"bot_id": botID, "target": target, "message": m,
			})
			res, err := a.handle.CallPlugin(pluginabi.MethodAdapterSend, req)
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
			json.Unmarshal(res, &out)
			return &out, nil
		}
		bot.SendAPI = func(action string, params map[string]any, out any) error {
			req, _ := json.Marshal(map[string]any{
				"bot_id": botID, "action": action, "params": params,
			})
			res, err := a.handle.CallPlugin(pluginabi.MethodAdapterAPI, req)
			if err != nil {
				return err
			}
			if out != nil && len(res) > 0 {
				// Keep protocol errors from {"error":...}-style responses even
				// if CallPlugin did not unwrap them.
				var resp struct {
					Error string `json:"error"`
				}
				if json.Unmarshal(res, &resp) == nil && resp.Error != "" {
					return errors.New(resp.Error)
				}
				return json.Unmarshal(res, out)
			}
			return nil
		}
		a.mu.Lock()
		a.bots[bot.ID] = bot
		a.mu.Unlock()
		if a.actx != nil {
			a.actx.RegisterBot(bot)
		}
	case "bot_disconnected":
		a.mu.Lock()
		bot, ok := a.bots[p.BotID]
		if ok {
			delete(a.bots, p.BotID)
		}
		a.mu.Unlock()
		if ok && a.actx != nil {
			a.actx.EmitBotDisconnected(bot, p.Reason)
		}
	case "event":
		var m map[string]any
		if err := json.Unmarshal(p.Event, &m); err != nil {
			return
		}
		a.dispatchEvent(m)
	case "log":
		if a.logger != nil {
			a.logger.Info("[ext-adapter] " + p.Msg)
		}
	}
}

// dispatchEvent builds a core.Event from the JSON emitted by an external adapter.
func (a *externalAdapter) dispatchEvent(m map[string]any) {
	getS := func(k string) string {
		if v, ok := m[k].(string); ok {
			return v
		}
		return ""
	}
	botID := getS("bot_id")
	a.mu.Lock()
	bot := a.bots[botID]
	if bot == nil {
		for _, b := range a.bots {
			bot = b
			break
		}
	}
	a.mu.Unlock()

	kind := getS("kind")
	if kind == "" {
		kind = core.KindMessage
	}
	evType := getS("type")
	if evType == "" {
		if mt := getS("message_type"); mt != "" {
			evType = "message." + mt
		} else {
			evType = kind
		}
	}

	rawMsg := getS("raw_message")
	if rawMsg == "" {
		rawMsg = getS("text")
	}
	var msg *core.Message
	if rawMsg != "" {
		msg = core.AsMessage(rawMsg)
	}

	sender := core.SenderInfo{}
	if s, ok := m["sender"].(map[string]any); ok {
		sender.UserID, _ = s["user_id"].(string)
		sender.Nickname, _ = s["nickname"].(string)
		sender.Card, _ = s["card"].(string)
		sender.Role, _ = s["role"].(string)
	}

	var timeI int64
	switch v := m["time"].(type) {
	case float64:
		timeI = int64(v)
	case string:
		timeI, _ = strconv.ParseInt(v, 10, 64)
	}

	ev := &core.Event{
		Kind:        kind,
		Type:        evType,
		Routes:      core.BuildRoutes(a.name, splitDot(evType)...),
		Adapter:     a.name,
		BotID:       botID,
		Bot:         bot,
		Time:        timeI,
		MessageType: getS("message_type"),
		SubType:     getS("sub_type"),
		UserID:      getS("user_id"),
		GroupID:     getS("group_id"),
		GroupName:   getS("group_name"),
		MessageID:   getS("message_id"),
		RawMessage:  rawMsg,
		Sender:      sender,
		Message:     msg,
		NoticeType:  getS("notice_type"),
		RequestType: getS("request_type"),
		OperatorID:  getS("operator_id"),
		Flag:        getS("flag"),
		Comment:     getS("comment"),
		MetaType:    getS("meta_event_type"),
	}
	if a.actx != nil {
		a.actx.Dispatch(ev)
	}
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
