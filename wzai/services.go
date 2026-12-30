package wzai

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"time"

	"github.com/wzai/wzai/core"
	serviceai "github.com/wzai/wzai/service/ai"
	serviceconfig "github.com/wzai/wzai/service/config"
	servicehelp "github.com/wzai/wzai/service/help"
	servicescreenshot "github.com/wzai/wzai/service/screenshot"
	servicewebui "github.com/wzai/wzai/service/webui"
)

// BuiltinServices returns the default service set wired into Runtime.Start.
// Individual services can be swapped by registering them before Start.
func BuiltinServices(cwd string) map[string]any {
	cfgSvc := serviceconfig.New(cwd)
	cfgSvc.Start()

	webuiSvc := servicewebui.New(nil, StaticWebUI())
	webuiSvc.SetConfigAPI(cfgSvc)
	webuiSvc.Bridge = nil // filled later by Runtime once it exists

	return map[string]any{
		"ai":         serviceai.New(),
		"config":     cfgSvc,
		"help":       servicehelp.New(),
		"screenshot": servicescreenshot.New(cwd),
		"webui":      webuiSvc,
	}
}

// registerBuiltinServices is called by Runtime.Start.
func (r *Runtime) registerBuiltinServices() {
	for name, svc := range BuiltinServices(r.cwd) {
		r.RegisterService(name, svc, false)
	}
	// webui close-tagging: wire the runtime bridge once services exist
	if svc, ok := r.GetService("webui"); ok {
		if web, ok := svc.(*servicewebui.Service); ok {
			web.Bridge = r.webuiBridge()
		}
	}
	// start the webui HTTP listener if configured
	if addr := r.webuiAddr(); addr != "" {
		r.startWebUI(addr)
	}

	// 带后台 goroutine 的服务必须在 Stop 时**一起停掉** ——
	// 否则「已经停止」的运行时仍有后台活动：
	// 配置监听器每 500ms 轮询一次、webui 的限流清理器也在跑，
	// 它们在关停后仍可能写日志/写文件
	// （Windows 上表现为临时目录「非空」删不掉）。
	r.addStopHook(func() {
		if v, ok := r.GetService("webui"); ok {
			if web, ok := v.(*servicewebui.Service); ok {
				web.Shutdown()
			}
		}
		if v, ok := r.GetService("config"); ok {
			if cfg, ok := v.(*serviceconfig.Service); ok {
				cfg.Close()
			}
		}
	})
}

var runtimeStart = time.Now()

// webuiBridge builds the bridge between the webui service and the runtime.
func (r *Runtime) webuiBridge() *servicewebui.RuntimeBridge {
	return &servicewebui.RuntimeBridge{
		Bots: func() []map[string]any {
			out := []map[string]any{}
			for _, b := range r.Bots() {
				out = append(out, map[string]any{
					"id":       b.ID,
					"adapter":  b.Adapter,
					"nickname": b.Nickname,
					"online":   b.Online,
				})
			}
			return out
		},
		Plugins: func() []servicewebui.PluginInfo {
			return r.pluginInfos()
		},
		DisablePlugin: func(name string) error {
			return r.unloadPlugin(name)
		},
		ReloadPlugin: func(name string) error {
			if err := ProtectedCorePluginError(name); err != nil {
				return err
			}
			return r.reloadExternalPlugin(name)
		},
		Health: func() map[string]any {
			return r.healthSummary()
		},
		AIUsage: func(rangeKey string) any {
			svc, ok := r.GetService("ai")
			if !ok {
				return nil
			}
			aiSvc, ok := svc.(*serviceai.Service)
			if !ok {
				return nil
			}
			if rangeKey == "" {
				rangeKey = "today"
			}
			return aiSvc.GetUsageSummary(rangeKey, "")
		},
		UptimeSec: func() float64 {
			return time.Since(runtimeStart).Seconds()
		},
		FrameworkConfig: func() map[string]any {
			// 持锁拷贝：热重载会改写这些字段，无锁读是数据竞争。
			c := r.frameworkConfigSnapshot()
			return map[string]any{
				"prefix":       c.Prefix,
				"owners":       c.Owners,
				"admins":       c.Admins,
				"plugins":      c.Plugins,
				"plugins_dir":  c.PluginsDir,
				"external_dir": c.ExternalDir,
				"log_level":    c.LogLevel,
				"dedup":        c.Dedup,
				"adapters":     keysOf(c.Adapters),
				"human":        humanConfigSummary(c.PluginConfigs),
			}
		},
		PluginCWDs: func(plugin string) []string {
			pluginsDir := r.frameworkConfigSnapshot().PluginsDir
			return []string{
				filepath.Join(r.cwd, pluginsDir, plugin),
				filepath.Join(r.cwd, "plugin", plugin),
				filepath.Join(r.cwd, "plugins", plugin),
			}
		},
		Adapters: func() []map[string]any {
			out := []map[string]any{}
			names := core.ListAdapterDefinitions()
			for _, name := range names {
				r.mu.Lock()
				running := false
				for _, a := range r.adapters {
					if a.Name() == name {
						running = true
						break
					}
				}
				r.mu.Unlock()
				out = append(out, map[string]any{
					"name":    name,
					"running": running,
				})
			}
			return out
		},
		AdaptersDetailed: func() []map[string]any {
			out := []map[string]any{}
			for _, name := range core.ListAdapterDefinitions() {
				def, _ := core.GetAdapterDefinition(name)
				entry := map[string]any{
					"name":    name,
					"version": def.Version,
					"running": r.AdapterRunning(name),
				}
				if def.Schema != nil {
					entry["schema"] = def.Schema
				}
				if insts := r.AdapterInstances(name); insts != nil {
					entry["instances"] = insts
				}
				out = append(out, entry)
			}
			sort.Slice(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
			return out
		},
		AdapterConfig: func(name string) map[string]any {
			return r.GetAdapterConfig(name)
		},
		AdapterUpdate: func(name string, cfg map[string]any) error {
			return r.ConfigureAdapter(name, cfg)
		},
		AIInstances: func() []map[string]any {
			svc, ok := r.GetService("ai")
			if !ok {
				return nil
			}
			aiSvc, ok := svc.(*serviceai.Service)
			if !ok {
				return nil
			}
			out := []map[string]any{}
			for _, inst := range aiSvc.ListInstances() {
				out = append(out, map[string]any{
					"id":       inst.ID,
					"provider": inst.Provider,
					"model":    inst.Model,
					"baseURL":  inst.BaseURL,
					"hasKey":   inst.APIKey != "",
					"thinking": inst.Thinking,
				})
			}
			return out
		},
		AIUpdateInstance: func(inst map[string]any) error {
			svc, ok := r.GetService("ai")
			if !ok {
				return fmt.Errorf("ai service unavailable")
			}
			aiSvc, ok := svc.(*serviceai.Service)
			if !ok {
				return fmt.Errorf("ai service wrong type")
			}
			id, _ := inst["id"].(string)
			provider, _ := inst["provider"].(string)
			model, _ := inst["model"].(string)
			baseURL, _ := inst["baseURL"].(string)
			apiKey, _ := inst["apiKey"].(string) // secrets only persisted via env/config, never logged

			if id == "" {
				id = provider + ":" + model
			}
			if model == "" || provider == "" {
				return fmt.Errorf("provider and model are required")
			}

			if existing, ok := aiSvc.GetInstance(id); ok {
				// update in place: only allow changing non-secret fields
				existing.Model = model
				existing.Provider = provider
				existing.BaseURL = baseURL
				if apiKey != "" {
					existing.APIKey = apiKey
				}
				return nil
			}
			if _, err := aiSvc.CreateInstance(id, provider, model, apiKey, baseURL); err != nil {
				return err
			}
			return nil
		},
		AIRemoveInstance: func(id string) error {
			svc, ok := r.GetService("ai")
			if !ok {
				return fmt.Errorf("ai service unavailable")
			}
			aiSvc, ok := svc.(*serviceai.Service)
			if !ok {
				return fmt.Errorf("ai service wrong type")
			}
			if !aiSvc.RemoveInstance(id) {
				return fmt.Errorf("instance %q not found", id)
			}
			return nil
		},
		AIBindRole: func(role, instanceID string) error {
			svc, ok := r.GetService("ai")
			if !ok {
				return fmt.Errorf("ai service unavailable")
			}
			aiSvc, ok := svc.(*serviceai.Service)
			if !ok {
				return fmt.Errorf("ai service wrong type")
			}
			return aiSvc.BindRole(role, instanceID)
		},
		FrameworkUpdate: func(patch map[string]any) error {
			if err := r.UpdateConfig(func(cfg *core.Config) {
				if v, ok := patch["prefix"].(string); ok && v != "" {
					cfg.Prefix = v
				}
				if v, ok := patch["log_level"].(string); ok && v != "" {
					cfg.LogLevel = v
					r.SetLogLevel(v)
				}
				if v, ok := patch["owners"].([]any); ok {
					cfg.Owners = v
				}
				if v, ok := patch["admins"].([]any); ok {
					cfg.Admins = v
				}
				if v, ok := patch["dedup"].(bool); ok {
					cfg.Dedup = v
				}
			}); err != nil {
				return err
			}
			// UpdateConfig refreshed perms; the prefix provider reads cfg live.
			return nil
		},
		FrameworkReload: func() error {
			r.reloadFrameworkConfig()
			return nil
		},
		FrameworkRestart: func() error {
			if r.onRestart == nil {
				return fmt.Errorf("host did not configure OnRestart")
			}
			// Webui-initiated: no originating chat to notify.
			return r.RequestRestart(nil, "webui")
		},
		BusStats: func() map[string]any {
			stats := r.bus.Stats()
			stats["middlewares"] = r.bus.MiddlewareStats()
			stats["waiters"] = r.waiters.Count()
			return stats
		},
		Commands: func() []any {
			cmds := r.commands.List()
			out := make([]any, 0, len(cmds))
			for _, c := range cmds {
				out = append(out, c)
			}
			return out
		},
		DedupStats: func() map[string]any {
			s := r.correlator.Stats()
			return map[string]any{
				"enabled":   r.dedupEnabled(),
				"observed":  s.Observed,
				"duplicate": s.Duplicate,
				"evicted":   s.Evicted,
				"groups":    s.Groups,
			}
		},
		ExternalPlugins: func() []servicewebui.ExternalPluginInfo {
			return r.externalPluginInfos()
		},
		GrantPluginPermissions: func(name string, perms []string, actor string) error {
			return r.GrantPluginPermissions(name, perms, actor)
		},
		RevokePluginPermissions: func(name string, perms []string, actor string) error {
			return r.RevokePluginPermissions(name, perms, actor)
		},
		ReloadExternalPlugins: func() error {
			return r.ReloadExternalPlugins()
		},
		ReloadModelConfig: func() error {
			svc, ok := r.GetService(HumanPluginName)
			if !ok || svc == nil {
				return nil
			}
			if reloader, ok := svc.(interface{ ReloadModelConfig() error }); ok {
				return reloader.ReloadModelConfig()
			}
			return nil
		},
		CWD: func() string {
			return r.cwd
		},
		ExternalDir: func() string {
			dir := r.frameworkConfigSnapshot().ExternalDir
			if dir == "" {
				dir = "plugins_ext"
			}
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(r.cwd, dir)
			}
			return dir
		},
	}
}

// externalPluginInfos enriches the permission states reported by the runtime
// with loaded status/version metadata for the WebUI.
func (r *Runtime) externalPluginInfos() []servicewebui.ExternalPluginInfo {
	states, err := r.PluginPermissionStates()
	if err != nil && r.logger != nil {
		r.logger.Warn("list plugin permission states failed", "err", err)
	}
	loadedPlugins := map[string]servicewebui.PluginInfo{}
	for _, info := range r.pluginInfos() {
		if info.External {
			loadedPlugins[info.Name] = info
		}
	}
	out := make([]servicewebui.ExternalPluginInfo, 0, len(states))
	for _, st := range states {
		kind := st.Kind
		if kind == "" {
			kind = "plugin"
		}
		version := ""
		loaded := false
		if info, ok := loadedPlugins[st.Name]; ok {
			loaded = true
			version = info.Version
		}
		if kind == "adapter" {
			if def, ok := core.GetAdapterDefinition(st.Name); ok && isExternalAdapterRegistered(r.cwd, st.Name) {
				version = def.Version
				loaded = r.AdapterRunning(st.Name)
			}
		}
		errMsg := ""
		if st.Status == PluginPermissionStatusError {
			errMsg = st.Reason
		}
		out = append(out, servicewebui.ExternalPluginInfo{
			Name:                 st.Name,
			Kind:                 kind,
			Version:              version,
			Path:                 st.Path,
			Status:               st.Status,
			RequestedPermissions: append([]string{}, st.Declared...),
			GrantedPermissions:   append([]string{}, st.Granted...),
			MissingPermissions:   append([]string{}, st.Missing...),
			Error:                errMsg,
			Reason:               st.Reason,
			Loaded:               loaded,
			ApprovedBy:           st.ApprovedBy,
			ApprovedAt:           st.ApprovedAt,
			RevokedBy:            st.RevokedBy,
			RevokedAt:            st.RevokedAt,
			UpdatedAt:            st.UpdatedAt,
			LastSeen:             st.LastSeen,
		})
	}
	return out
}

// healthSummary 汇总框架健康状态（非敏感信息）：human 内核、适配器数量、
// WebUI 状态、已加载插件数量。
func (r *Runtime) healthSummary() map[string]any {
	human := map[string]any{
		"plugin":  HumanPluginName,
		"loaded":  false,
		"running": false,
		"status":  "unavailable",
	}
	if svc, ok := r.GetService(HumanPluginName); ok && svc != nil {
		if h, ok := svc.(interface{ Health() map[string]any }); ok {
			if m := h.Health(); m != nil {
				human = m
			}
		}
	}

	r.mu.Lock()
	runningAdapters := len(r.adapters)
	configuredAdapters := len(r.cfg.Adapters)
	r.mu.Unlock()

	cfg := r.frameworkConfigSnapshot()
	webuiEnabled := true
	if m, ok := cfg.PluginConfigs["webui"].(map[string]any); ok {
		if enabled, ok := m["enabled"].(bool); ok {
			webuiEnabled = enabled
		}
	}
	webuiPages := 0
	if svc, ok := r.GetService("webui"); ok {
		if web, ok := svc.(*servicewebui.Service); ok {
			webuiPages = len(web.ListPages())
		}
	}

	return map[string]any{
		"human":    human,
		"adapters": runningAdapters,
		"adapters_detail": map[string]any{
			"running":    runningAdapters,
			"configured": configuredAdapters,
			"available":  len(core.ListAdapterDefinitions()),
		},
		"webui": map[string]any{
			"enabled": webuiEnabled,
			"pages":   webuiPages,
			"version": servicewebui.WebUIVersion,
		},
		"plugins": len(r.ListPlugins()),
	}
}

// humanConfigSummary 提取 plugin_configs.human 的非敏感配置字段用于只读展示；
// 名单类字段只暴露数量，避免把用户 ID / 群号直接展示到面板。
func humanConfigSummary(pluginConfigs map[string]any) map[string]any {
	out := map[string]any{}
	if pluginConfigs == nil {
		return out
	}
	m, ok := pluginConfigs[HumanPluginName].(map[string]any)
	if !ok || m == nil {
		return out
	}
	for _, key := range []string{
		"enabled", "allow_headless", "instance_dir", "resource_dir",
		"disable_webui", "ignore_self", "fetch_images", "max_image_bytes",
		"max_triggers_per_window", "trigger_window_seconds", "dedup_window_seconds",
		"group_cooldown_seconds", "dynamic_delay_enabled", "poke_cooldown_seconds",
	} {
		if v, ok := m[key]; ok {
			out[key] = v
		}
	}
	for key, countKey := range map[string]string{
		"operators":        "operators_count",
		"nicknames":        "nicknames_count",
		"whitelist_groups": "whitelist_groups_count",
		"blacklist_groups": "blacklist_groups_count",
	} {
		if v, ok := m[key]; ok {
			switch list := v.(type) {
			case []any:
				out[countKey] = len(list)
			case []string:
				out[countKey] = len(list)
			case string:
				if list != "" {
					out[countKey] = 1
				} else {
					out[countKey] = 0
				}
			}
		}
	}
	return out
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// webuiAddr returns the configured webui listen address, or "" to disable.
func (r *Runtime) webuiAddr() string {
	if r.cfg.PluginConfigs == nil {
		return ":8080"
	}
	if v, ok := r.cfg.PluginConfigs["webui"]; ok {
		if m, ok := v.(map[string]any); ok {
			if enabled, ok := m["enabled"].(bool); ok && !enabled {
				return ""
			}
			if addr, ok := m["addr"].(string); ok && addr != "" {
				return addr
			}
		}
	}
	return ":8080"
}

// startWebUI serves the webui on addr in the background.
func (r *Runtime) startWebUI(addr string) {
	svc, ok := r.GetService("webui")
	if !ok {
		return
	}
	webuiSvc, ok := svc.(*servicewebui.Service)
	if !ok {
		return
	}

	// Enable user-backed auth; users.json persisted under data/webui.
	isNew, err := webuiSvc.EnableAuth(filepath.Join(r.cwd, "data", "webui"))
	if err != nil {
		r.logger.Warn("webui auth init failed", "err", err)
	}
	if isNew {
		r.logger.Warn("webui initialized with empty user store",
			"hint", "configure the root password at /auth/login (first login) or via .auth bind")
	}
	// 幂等引导默认 Agent：无 agents 时创建 default，已有单 Agent 视为默认。
	if acc := webuiSvc.Accounts(); acc != nil {
		if def, derr := acc.EnsureDefaultAgent(); derr != nil {
			r.logger.Warn("default agent bootstrap skipped", "err", derr)
		} else if def != nil {
			r.logger.Info("default agent ready", "agent_id", def.ID, "name", def.Name)
		}
	}

	// hook log stream into framework logger so webui shows live lines
	if r.logFanout != nil {
		removeSink := r.logFanout.addSink(func(level, msg string) { webuiSvc.Log(level, msg) })
		r.addStopHook(removeSink)
	}

	// Resolve a free port before wiring so the log line tells the truth.
	addr = pickFreeAddr(addr)

	// The middleware stack mirrors the industry-standard ordering:
	//   request-id -> security headers -> body limit -> gzip -> CSRF ->
	//   auth -> rate limiting -> mux
	// Each layer only wraps what it needs, so static assets are untouched.
	key := webuiSvc.SecurityKey()
	var handler http.Handler = webuiSvc.Handler()
	handler = servicewebui.WithLoginThrottle(webuiSvc.LoginLimiter(), handler)
	handler = webuiSvc.AuthMiddleware(handler)
	handler = servicewebui.WithCSRF(handler, key)
	handler = servicewebui.WithGzip(handler)
	handler = servicewebui.WithBodyLimit(handler)
	handler = servicewebui.WithSecurityHeaders(handler)
	handler = servicewebui.WithRequestID(handler)
	// Seed the CSRF cookie on first page load (the SPA echoes it in a header).
	handler = servicewebui.WithCSRFCookie(handler, key)

	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// No Read/Write timeouts: they would kill long-lived SSE log streams.
		// Safety comes from ReadHeaderTimeout + the per-request body limit.
		IdleTimeout: 120 * time.Second,
	}
	go func() {
		r.logger.Info("webui listening", "addr", addr)
		webuiSvc.Log("INFO", "webui listening on "+addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			r.logger.Error("webui listen failed", "err", err)
		}
	}()
	r.addStopHook(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		webuiSvc.Shutdown()
	})
}

// notifyOwnersWebUIToken / sendWebUITokenToOwners / deliverToken are retained as
// no-ops — the new design relies on per-user bot login (`.auth login`) instead
// of a single global owner token.

func (r *Runtime) notifyOwnersWebUIToken(_ string, _ time.Time) {}

func (r *Runtime) sendWebUITokenToOwners(_ string, _ time.Time) {}

func (r *Runtime) deliverToken(_ *core.Bot, _ *core.Config, _ string, _ time.Time) {}
