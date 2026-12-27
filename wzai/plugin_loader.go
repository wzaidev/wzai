package wzai

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
)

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
	dir := r.cfg.ExternalDir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(r.cwd, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			r.logger.Warn("external plugin scan failed", "dir", dir, "err", err)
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
		handle, err := host.Load(path)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: load: %v", e.Name(), err))
			continue
		}
		info, err := handle.Register()
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: register: %v", e.Name(), err))
			handle.Unload()
			continue
		}
		if r.externalDisabled(info.Name) {
			r.logger.Info("external plugin disabled by config", "plugin", info.Name)
			handle.Unload()
			continue
		}
		if info.Kind == "adapter" {
			if _, exists := core.GetAdapterDefinition(info.Name); exists {
				r.logger.Warn("external adapter shadows existing adapter name, skipped", "adapter", info.Name)
				handle.Unload()
				continue
			}
			r.registerExternalAdapter(info, handle)
			continue
		}
		plugins = append(plugins, r.wrapExternalPlugin(info, handle))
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

// wrapExternalPlugin adapts a loaded native plugin to the Plugin contract.
// Events are forwarded to the plugin over JSON-RPC as serialized *core.Event;
// plugin->host calls (reply/send/log/getConfig/getService) are served here.
func (r *Runtime) wrapExternalPlugin(info pluginhost.PluginInfo, handle *pluginhost.Handle) Plugin {
	priority := 0
	if r.cfg != nil && r.cfg.External != nil {
		if ec, ok := r.cfg.External[info.Name]; ok {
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
		}
		return pluginabi.RPCResponse{ID: req.ID, Error: "unknown method: " + req.Method}
	})

	p.Setup = func(ctx *Context) (func(), error) {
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
			// native plugins are single-threaded: serialize delivery
			r.extMu.Lock()
			handle.DispatchEvent(raw)
			r.extMu.Unlock()
		})

		return func() {
			// Shutdown is delivered once; Unload is idempotent and also calls
			// Shutdown as a fallback if the handle was never shut down here.
			handle.Shutdown()
			handle.Unload()
		}, nil
	}
	return p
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
		"routes": ev.Routes,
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
	// find its file
	dir := r.cfg.ExternalDir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(r.cwd, dir)
	}
	if err := r.unloadPlugin(name); err != nil {
		return err
	}
	ext := pluginFileExt()
	candidates, _ := filepath.Glob(filepath.Join(dir, name+"*"+ext))
	if len(candidates) == 0 {
		return fmt.Errorf("plugin file for %q not found in %s", name, dir)
	}
	host := pluginhost.New(r.logger)
	handle, err := host.Load(candidates[0])
	if err != nil {
		return err
	}
	info, err := handle.Register()
	if err != nil {
		handle.Unload()
		return err
	}
	return r.loadPlugin(r.wrapExternalPlugin(info, handle), false, nil)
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
