package wzai

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/wzai/wzai/core"
	servicehelp "github.com/wzai/wzai/service/help"
	servicewebui "github.com/wzai/wzai/service/webui"
)

// HumanPluginName 是 wzai 常驻核心插件 human 的名称。
const HumanPluginName = "human"

// ErrHumanCorePlugin 表示尝试在运行期热卸载/重载/禁用 human 核心插件。
var ErrHumanCorePlugin = errors.New("human 是常驻核心插件，不能热卸载/重载，请重启进程")

// ProtectedCorePluginError 返回核心常驻插件保护错误；非核心插件返回 nil。
// 供运行时生命周期方法与插件管理命令/WebUI 桥接共用同一判断与文案。
func ProtectedCorePluginError(name string) error {
	if name == HumanPluginName {
		return ErrHumanCorePlugin
	}
	return nil
}

// Plugin is the plugin contract (mioku MiokuPlugin equivalent).
type Plugin struct {
	Name         string
	Version      string
	Priority     int // lower runs earlier; default 100
	Description  string
	Dependencies []string // service names this plugin requires
	// Manifest optionally declares help/access hooks (mioku package.json#"mioku").
	Manifest *PluginManifest
	Setup    func(ctx *Context) (func(), error)
}

// DefinePlugin fills defaults and returns the plugin.
func DefinePlugin(p Plugin) Plugin {
	if p.Priority == 0 {
		p.Priority = 100
	}
	return p
}

// Options controls framework startup.
type Options struct {
	CWD            string
	Logger         *slog.Logger
	BuiltinPlugins []Plugin
	// OnRestart is invoked when a plugin calls ctx.Restart(); embedders
	// typically persist the marker and re-exec the process.
	OnRestart func(reason string)
}

// Runtime is a running wzai instance.
type Runtime struct {
	mu      sync.Mutex
	cfg     *core.Config
	cfgPath string
	cwd     string
	logger  *slog.Logger

	bus  *core.EventBus
	caps *core.CapabilityRegistry

	// perm resolves roles (owner/admin/group owner) and access-control rules.
	perm *core.Permission
	// commands is the shared command registry; commands consume events before
	// route handlers run.
	commands *core.CommandManager
	// waiters implements "wait for the next message" interactive flows.
	waiters *core.WaitManager
	// correlator dedups the same event arriving via several adapters.
	correlator *core.Correlator

	bots     map[string]*core.Bot // key: adapter:bot_id
	services map[string]any
	svcMu    sync.RWMutex

	adapters    []core.Adapter
	adapterCtxs []*core.AdapterContext

	plugins  map[string]*pluginEntry
	pluginMu sync.Mutex

	cron *cron.Cron

	// logFanout is the shared log sink registry (webui mirrors log lines).
	logFanout *logFanout
	logLevel  *slog.LevelVar
	logFile   *dailyFileHandler
	logRing   *logRing
	stopHooks []func()
	onRestart func(reason string)
	// extMu serializes native-plugin event delivery: C plugins are not
	// reentrant, and JSON-RPC is synchronous over a single entry point.
	extMu sync.Mutex

	stopOnce sync.Once
	stopped  chan struct{}
	// ready is closed once Start finished wiring adapters and plugins; stop
	// requests arriving earlier (e.g. console EOF during startup) wait for it.
	ready chan struct{}
}

type pluginEntry struct {
	plugin   Plugin
	ctx      *Context
	cleanup  func()
	builtin  bool
	manifest *PluginManifest
	// setupFunc is retained so builtin plugins can be reloaded in place.
	setupFunc func(ctx *Context) (func(), error)
}

// PluginManifest is the metadata a plugin may declare (mioku package.json#"mioku" equivalent).
type PluginManifest struct {
	Services    []string          `json:"services" yaml:"services"`
	Help        *PluginHelp       `json:"help" yaml:"help"`
	AccessHooks []core.AccessHook `json:"accessHooks" yaml:"accessHooks"`
}

type PluginHelp struct {
	Title       string        `json:"title" yaml:"title"`
	Description string        `json:"description" yaml:"description"`
	Commands    []HelpCommand `json:"commands" yaml:"commands"`
}

type HelpCommand struct {
	Cmd   string `json:"cmd" yaml:"cmd"`
	Desc  string `json:"desc" yaml:"desc"`
	Usage string `json:"usage,omitempty" yaml:"usage,omitempty"`
	Role  string `json:"role,omitempty" yaml:"role,omitempty"` // master|owner|admin|member
}

// AccessHook is kept as an alias so existing manifests keep compiling.
type AccessHook = core.AccessHook

// Start boots the framework (mioku start() equivalent).
func Start(opts Options) (*Runtime, error) {
	cwd := opts.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	cfg, err := LoadConfig(cwd)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	levelVar := new(slog.LevelVar)
	levelVar.Set(LevelFromString(cfg.LogLevel))

	baseLogger := opts.Logger
	var inner slog.Handler
	var fileLogger *dailyFileHandler
	if baseLogger != nil {
		inner = baseLogger.Handler()
	} else {
		fileLogger = newDailyFileLogger(filepath.Join(cwd, "logs"),
			slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: levelVar}))
		inner = fileLogger
	}
	logger, fanout := newLogTee(&levelHandler{inner: inner, level: levelVar})

	r := &Runtime{
		cfg:        cfg,
		cfgPath:    ConfigPath(cwd),
		cwd:        cwd,
		logger:     logger,
		logFanout:  fanout,
		logLevel:   levelVar,
		bus:        core.NewEventBus(logger),
		caps:       core.NewCapabilityRegistry(),
		perm:       core.NewPermission(),
		waiters:    core.NewWaitManager(),
		correlator: core.NewCorrelator(),
		bots:       map[string]*core.Bot{},
		services:   map[string]any{},
		plugins:    map[string]*pluginEntry{},
		stopped:    make(chan struct{}),
		ready:      make(chan struct{}),
		cron:       cron.New(cron.WithSeconds()),
		onRestart:  opts.OnRestart,
	}
	if fileLogger != nil {
		r.logFile = fileLogger
	}
	r.logRing = newLogRing(400)
	r.logFanout.addSink(func(level, msg string) {
		r.logRing.append(level + " " + msg)
	})
	r.perm.SetOwners(cfg.Owners)
	r.perm.SetAdmins(cfg.Admins)
	r.commands = core.NewCommandManager(r.perm, func() string { return r.prefix() }, logger)
	r.cron.Start()

	// builtin services (mioku service-* equivalents)
	r.registerBuiltinServices()

	// install the dispatch pipeline (dedup -> command -> bus) before anything
	// can emit events.
	r.installPipeline()

	// access-control policy (optional): config/core/access-control.json
	if err := r.ReloadAccessControl(); err != nil {
		r.logger.Warn("access-control load failed", "err", err)
	}

	// hot-reload framework-level config (prefix/owners/admins/log_level/dedup)
	go r.watchConfig()

	// external adapters & plugins: one scan loads each native library once and
	// splits them by kind (adapter vs plugin).
	externalPlugins := r.scanExternalPlugins()

	// adapters
	for name, rawCfg := range cfg.Adapters {
		if err := r.startAdapter(name, rawCfg); err != nil {
			r.logger.Error("adapter start failed", "adapter", name, "err", err)
		}
	}

	// plugins: builtin first, then external/others grouped by priority
	all := append([]Plugin{}, opts.BuiltinPlugins...)
	for _, p := range all {
		if err := r.loadPlugin(DefinePlugin(p), true, p.Manifest); err != nil {
			r.logger.Error("builtin plugin failed", "plugin", p.Name, "err", err)
		}
	}
	// external native plugins (already loaded and registered by the scan above)
	for _, p := range externalPlugins {
		if err := r.loadPlugin(p, false, p.Manifest); err != nil {
			r.logger.Error("external plugin failed", "plugin", p.Name, "err", err)
		}
	}

	r.bus.DispatchDirect(&core.Event{Kind: core.KindMeta, Type: "runtime:ready", Routes: []string{"runtime:ready"}})
	r.logger.Info("wzai ready", "plugins", len(r.plugins), "bots", len(r.bots),
		"commands", r.commands.Count())

	// A restart requested before shutdown is confirmed in the originating chat.
	if marker := consumeRestartMarker(cwd); marker != nil {
		go r.notifyRestart(marker)
	}
	close(r.ready)
	return r, nil
}

func (r *Runtime) startAdapter(name string, rawCfg any) error {
	def, ok := core.GetAdapterDefinition(name)
	if !ok {
		return fmt.Errorf("adapter %q not registered (missing import?)", name)
	}
	cfgMap, _ := rawCfg.(map[string]any)
	if def.ValidateConfig != nil {
		if err := def.ValidateConfig(cfgMap); err != nil {
			return err
		}
	}
	adapter, err := def.Create(core.AdapterCreateContext{Config: cfgMap, Logger: r.logger.With("adapter", name)})
	if err != nil {
		return err
	}
	actx := core.NewAdapterContext(name, r.bus, r.caps, &core.RuntimeHooks{
		Logger: r.logger.With("adapter", name),
		OnBotConnected: func(bot *core.Bot) {
			r.mu.Lock()
			if prev, ok := r.bots[bot.Adapter+":"+bot.ID]; ok && prev != bot {
				// A reconnecting account replaces the stale bot handle.
				r.bots[bot.Adapter+":"+bot.ID] = bot
			} else {
				r.bots[bot.Adapter+":"+bot.ID] = bot
			}
			r.mu.Unlock()
			r.bus.DispatchDirect(&core.Event{Kind: core.KindMeta, Type: "bot:connected", Adapter: bot.Adapter, BotID: bot.ID, Bot: bot, Routes: []string{"bot:connected"}})
			r.logger.Info("bot connected", "adapter", bot.Adapter, "bot", bot.ID, "nickname", bot.Nickname)
		},
		OnBotDisconnected: func(bot *core.Bot, reason string) {
			r.mu.Lock()
			if cur, ok := r.bots[bot.Adapter+":"+bot.ID]; ok && cur == bot {
				delete(r.bots, bot.Adapter+":"+bot.ID)
			}
			r.mu.Unlock()
			r.bus.DispatchDirect(&core.Event{Kind: core.KindMeta, Type: "bot:disconnected", Adapter: bot.Adapter, BotID: bot.ID, Bot: bot, Routes: []string{"bot:disconnected"}})
			r.logger.Info("bot disconnected", "adapter", bot.Adapter, "bot", bot.ID, "reason", reason)
		},
		OnStopRequest: func(reason string) {
			go r.Stop(reason)
		},
		AddAdmin: func(id string) {
			r.AddConfigAdmin(id)
		},
	})
	if err := adapter.Start(actx); err != nil {
		actx.Cleanup()
		return err
	}
	// Adapters that bind listeners expose WaitReady so startup is deterministic.
	if wr, ok := adapter.(interface{ WaitReady() }); ok {
		wr.WaitReady()
	}
	actx.WaitForStarts()
	r.mu.Lock()
	r.adapters = append(r.adapters, adapter)
	r.adapterCtxs = append(r.adapterCtxs, actx)
	r.mu.Unlock()
	r.logger.Info("adapter started", "adapter", name)
	return nil
}

// stopAdapter stops and removes a running adapter by name. No error if not running.
func (r *Runtime) stopAdapter(name string, reason string) error {
	r.mu.Lock()
	idx := -1
	for i, a := range r.adapters {
		if a.Name() == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return nil
	}
	adapter := r.adapters[idx]
	actx := r.adapterCtxs[idx]
	r.adapters = append(r.adapters[:idx], r.adapters[idx+1:]...)
	r.adapterCtxs = append(r.adapterCtxs[:idx], r.adapterCtxs[idx+1:]...)
	r.mu.Unlock()

	actx.Cleanup()
	if err := adapter.Stop(reason); err != nil {
		return err
	}
	r.logger.Info("adapter stopped", "adapter", name, "reason", reason)
	return nil
}

// GetAdapterConfig returns the current effective config of an adapter from wzai.yaml.
func (r *Runtime) GetAdapterConfig(name string) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cfg.Adapters == nil {
		return nil
	}
	raw, ok := r.cfg.Adapters[name]
	if !ok {
		return nil
	}
	m, _ := raw.(map[string]any)
	return m
}

// AdapterRunning reports whether the named adapter is running.
func (r *Runtime) AdapterRunning(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.adapters {
		if a.Name() == name {
			return true
		}
	}
	return false
}

// AdapterInstances returns runtime instance info if the adapter supports it.
func (r *Runtime) AdapterInstances(name string) []core.AdapterInstanceInfo {
	r.mu.Lock()
	var adapter core.Adapter
	for _, a := range r.adapters {
		if a.Name() == name {
			adapter = a
			break
		}
	}
	r.mu.Unlock()
	if adapter == nil {
		return nil
	}
	if rep, ok := adapter.(core.InstanceReporter); ok {
		return rep.Instances()
	}
	return nil
}

// ConfigureAdapter persists a new config for an adapter and hot-restarts it.
// An empty config (nil map or one with no "instances" for instance adapters)
// disables and stops the adapter.
func (r *Runtime) ConfigureAdapter(name string, rawCfg map[string]any) error {
	if _, ok := core.GetAdapterDefinition(name); !ok {
		return fmt.Errorf("adapter %q not registered", name)
	}

	// Validate before touching anything when config is non-empty.
	if len(rawCfg) > 0 {
		if def, ok := core.GetAdapterDefinition(name); ok && def.ValidateConfig != nil {
			if err := def.ValidateConfig(rawCfg); err != nil {
				return err
			}
		}
	}

	r.mu.Lock()
	prev, hadPrev := r.cfg.Adapters[name]
	if len(rawCfg) == 0 {
		delete(r.cfg.Adapters, name)
	} else {
		if r.cfg.Adapters == nil {
			r.cfg.Adapters = map[string]any{}
		}
		r.cfg.Adapters[name] = rawCfg
	}
	r.mu.Unlock()

	if err := SaveConfig(r.cfgPath, r.cfg); err != nil {
		// rollback in-memory config
		r.mu.Lock()
		if hadPrev {
			r.cfg.Adapters[name] = prev
		} else {
			delete(r.cfg.Adapters, name)
		}
		r.mu.Unlock()
		return err
	}

	if err := r.stopAdapter(name, "reconfigure"); err != nil {
		r.logger.Warn("adapter stop before reconfigure failed", "adapter", name, "err", err)
	}
	if len(rawCfg) == 0 {
		return nil
	}
	if err := r.startAdapter(name, rawCfg); err != nil {
		return err
	}
	return nil
}

func (r *Runtime) loadPlugin(p Plugin, builtin bool, manifest *PluginManifest) error {
	r.pluginMu.Lock()
	if _, exists := r.plugins[p.Name]; exists {
		r.pluginMu.Unlock()
		return fmt.Errorf("plugin %q already loaded", p.Name)
	}
	r.pluginMu.Unlock()

	// Warn about declared service dependencies that are not available yet.
	for _, dep := range p.Dependencies {
		if _, ok := r.GetService(dep); !ok {
			r.logger.Warn("plugin dependency missing", "plugin", p.Name, "service", dep)
		}
	}
	if manifest == nil {
		manifest = p.Manifest
	}

	ctx := newContext(r, p.Name, p.Priority)
	if manifest != nil {
		ctx.manifest = manifest
		if len(manifest.AccessHooks) > 0 {
			r.commands.SetAccessHooks(p.Name, manifest.AccessHooks)
		}
		if manifest.Help != nil {
			r.registerManifestHelp(p.Name, manifest.Help)
		}
	}
	disposeManifest := func() {
		r.commands.SetAccessHooks(p.Name, nil)
		if manifest != nil && manifest.Help != nil {
			r.unregisterManifestHelp(p.Name)
		}
	}

	cleanup, err := p.Setup(ctx)
	if err != nil {
		ctx.dispose()
		disposeManifest()
		return fmt.Errorf("plugin %q setup: %w", p.Name, err)
	}
	r.pluginMu.Lock()
	r.plugins[p.Name] = &pluginEntry{
		plugin: p, ctx: ctx, cleanup: cleanup, builtin: builtin,
		manifest: manifest, setupFunc: p.Setup,
	}
	r.pluginMu.Unlock()
	r.logger.Info("plugin loaded", "plugin", p.Name,
		"commands", r.commands.Count(), "services", len(p.Dependencies))
	r.syncHelpCatalog()
	return nil
}

// syncHelpCatalog pushes the live command registry into the help service so
// `.help` and the webui always reflect the current command set.
func (r *Runtime) syncHelpCatalog() {
	svc, ok := r.GetService("help")
	if !ok {
		return
	}
	hs, ok := svc.(*servicehelp.Service)
	if !ok {
		return
	}
	cmds := r.commands.List()
	merged := make([]servicehelp.Command, 0, len(cmds))
	for _, c := range cmds {
		merged = append(merged, servicehelp.Command{
			Cmd:    c.Name,
			Desc:   c.Description,
			Usage:  c.Usage,
			Role:   string(c.Permission),
			Plugin: c.Plugin,
			Alias:  strings.Join(c.Aliases, "/"),
		})
	}
	hs.MergeCommands(merged)
}

// unloadPlugin 热卸载一个插件。human 是常驻核心插件，禁止热卸载。
func (r *Runtime) unloadPlugin(name string) error {
	if err := ProtectedCorePluginError(name); err != nil {
		return err
	}
	return r.unloadPluginForShutdown(name)
}

// unloadPluginForShutdown 是进程关闭路径使用的卸载（允许卸载 human 并执行其
// cleanup，释放 agent 内核资源）。
func (r *Runtime) unloadPluginForShutdown(name string) error {
	r.pluginMu.Lock()
	entry, ok := r.plugins[name]
	if ok {
		delete(r.plugins, name)
	}
	r.pluginMu.Unlock()
	if !ok {
		return fmt.Errorf("plugin %q not loaded", name)
	}
	// ctx-internal disposers first, then the setup-returned cleanup (mioku order).
	entry.ctx.dispose()
	if entry.cleanup != nil {
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					r.logger.Warn("plugin cleanup panic", "plugin", name, "err", rec)
				}
			}()
			entry.cleanup()
		}()
	}
	r.logger.Info("plugin unloaded", "plugin", name)
	return nil
}

// reloadPlugin re-runs a plugin's setup in place. Builtin plugins are
// supported (mioku behaviour) as well as external ones. human 是常驻核心插件，
// 禁止热重载（请重启进程）。
func (r *Runtime) reloadPlugin(name string) error {
	if err := ProtectedCorePluginError(name); err != nil {
		return err
	}
	r.pluginMu.Lock()
	entry, ok := r.plugins[name]
	var p Plugin
	var builtin bool
	var manifest *PluginManifest
	if ok {
		p = entry.plugin
		builtin = entry.builtin
		manifest = entry.manifest
	}
	r.pluginMu.Unlock()
	if !ok {
		return fmt.Errorf("plugin %q not loaded", name)
	}
	if !builtin {
		return r.reloadExternalPlugin(name)
	}
	if err := r.unloadPlugin(name); err != nil {
		return err
	}
	// p carries the original priority/setup so the reload is faithful.
	return r.loadPlugin(DefinePlugin(p), true, manifest)
}

// Stop gracefully shuts the runtime down.
func (r *Runtime) Stop(reason string) {
	// A stop requested while Start is still wiring (e.g. the console hit EOF
	// immediately) must wait so it cannot race plugin setup.
	select {
	case <-r.ready:
	case <-r.stopped:
		return
	}
	r.stopOnce.Do(func() {
		r.logger.Info("wzai shutting down", "reason", reason)
		r.bus.DispatchDirect(&core.Event{Kind: core.KindMeta, Type: "runtime:shutdown", Routes: []string{"runtime:shutdown"}})
		r.cron.Stop()
		r.waiters.CancelAll()

		// 先停止 adapter / 消息入口，再卸载插件：保证插件 cleanup 期间
		// 不会有 adapter 继续投递消息，也不会向仍在运行的 adapter 之外发消息。
		r.mu.Lock()
		adapters := append([]core.Adapter{}, r.adapters...)
		actxs := append([]*core.AdapterContext{}, r.adapterCtxs...)
		r.mu.Unlock()
		for i := len(adapters) - 1; i >= 0; i-- {
			actxs[i].Logger().Info("stopping adapter")
			if err := adapters[i].Stop(reason); err != nil {
				r.logger.Error("adapter stop failed", "err", err)
			}
		}

		r.pluginMu.Lock()
		names := make([]string, 0, len(r.plugins))
		for n := range r.plugins {
			names = append(names, n)
		}
		r.pluginMu.Unlock()
		for _, n := range names {
			// 关闭路径必须能卸载 human（含其 agent 内核 cleanup）。
			r.unloadPluginForShutdown(n)
		}
		r.caps.Clear()
		r.waiters.CancelAll()
		r.runStopHooks()
		if r.logFile != nil {
			r.logFile.Close()
		}
		close(r.stopped)
	})
}

// addStopHook 注册一个停止钩子。
//
// stopHooks 会被多个 goroutine 访问：运行期由配置监听器、事件服务等追加，
// 而 Stop() 在另一个 goroutine 里取出并清空。没有锁保护时这是一个真实的数据
// 竞争（go test -race 能稳定复现），后果不只是「读到旧值」——
// 追加时写切片头、清空时写切片头并发，可能丢掉钩子，
// 让配置监听器 goroutine 永远收不到停止信号而泄漏。
func (r *Runtime) addStopHook(hook func()) {
	if hook == nil {
		return
	}
	r.mu.Lock()
	r.stopHooks = append(r.stopHooks, hook)
	r.mu.Unlock()
}

// runStopHooks 取出并执行全部停止钩子。
//
// 钩子一律在锁外执行：钩子内部可能回调 Runtime 的其它方法
// （那些方法也要拿 r.mu），持锁执行会直接死锁。
func (r *Runtime) runStopHooks() {
	r.mu.Lock()
	hooks := r.stopHooks
	r.stopHooks = nil
	r.mu.Unlock()
	for _, hook := range hooks {
		if hook != nil {
			hook()
		}
	}
}

func (r *Runtime) Wait() { <-r.stopped }

// Done returns a channel closed when the runtime stopped.
func (r *Runtime) Done() <-chan struct{} { return r.stopped }

// Plugins returns the plugin manager facade (what plugins see via ctx.Plugins()).
func (r *Runtime) Plugins() *PluginManager { return &PluginManager{r: r} }

func (r *Runtime) Config() *core.Config           { return r.cfg }
func (r *Runtime) Bus() *core.EventBus            { return r.bus }
func (r *Runtime) Caps() *core.CapabilityRegistry { return r.caps }
func (r *Runtime) Logger() *slog.Logger           { return r.logger }
func (r *Runtime) CWD() string                    { return r.cwd }

// Bots returns all connected bots.
func (r *Runtime) Bots() []*core.Bot {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*core.Bot, 0, len(r.bots))
	for _, b := range r.bots {
		out = append(out, b)
	}
	return out
}

func (r *Runtime) FirstBot() *core.Bot {
	for _, b := range r.Bots() {
		return b
	}
	return nil
}

// manifestHelp registers a plugin's declared help block into the help service.
func (r *Runtime) registerManifestHelp(plugin string, h *PluginHelp) {
	svc, ok := r.GetService("help")
	if !ok {
		return
	}
	hs, ok := svc.(*servicehelp.Service)
	if !ok {
		return
	}
	cmds := make([]servicehelp.Command, 0, len(h.Commands))
	for _, c := range h.Commands {
		cmds = append(cmds, servicehelp.Command{Cmd: c.Cmd, Desc: c.Desc, Usage: c.Usage, Role: c.Role})
	}
	hs.RegisterHelp(plugin, servicehelp.PluginHelp{
		Title: h.Title, Description: h.Description, Commands: cmds,
	})
}

func (r *Runtime) unregisterManifestHelp(plugin string) {
	if svc, ok := r.GetService("help"); ok {
		if hs, ok := svc.(*servicehelp.Service); ok {
			hs.UnregisterHelp(plugin)
		}
	}
}

// RegisterService adds a service API object to the registry (ctx.addService equivalent).
func (r *Runtime) RegisterService(name string, api any, cover bool) error {
	r.svcMu.Lock()
	defer r.svcMu.Unlock()
	if _, exists := r.services[name]; exists && !cover {
		return fmt.Errorf("service %q already registered", name)
	}
	r.services[name] = api
	return nil
}

func (r *Runtime) GetService(name string) (any, bool) {
	r.svcMu.RLock()
	defer r.svcMu.RUnlock()
	v, ok := r.services[name]
	return v, ok
}

func (r *Runtime) ListPlugins() []string {
	r.pluginMu.Lock()
	defer r.pluginMu.Unlock()
	out := make([]string, 0, len(r.plugins))
	for n := range r.plugins {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// pluginInfos returns loaded plugin metadata for the webui.
func (r *Runtime) pluginInfos() []servicewebui.PluginInfo {
	r.pluginMu.Lock()
	defer r.pluginMu.Unlock()
	out := make([]servicewebui.PluginInfo, 0, len(r.plugins))
	for _, e := range r.plugins {
		out = append(out, servicewebui.PluginInfo{
			Name:        e.plugin.Name,
			Version:     e.plugin.Version,
			Description: e.plugin.Description,
			External:    !e.builtin,
			Priority:    e.plugin.Priority,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// LoadPluginForTest exposes loadPlugin for testing.
func (r *Runtime) LoadPluginForTest(p Plugin) error { return r.loadPlugin(p, false, nil) }

// DataDir returns the per-plugin data directory, creating it.
func (r *Runtime) DataDir(plugin string) string {
	p := filepath.Join(r.cwd, "data", plugin)
	os.MkdirAll(p, 0o755)
	return p
}

// Schedule registers a cron job (6-field, with seconds) for a plugin.
func (r *Runtime) Schedule(spec string, job func()) (cron.EntryID, error) {
	return r.cron.AddFunc(spec, job)
}

func (r *Runtime) RemoveSchedule(id cron.EntryID) { r.cron.Remove(id) }

// UpdateConfig persists a config mutation back to wzai.yaml and refreshes the
// runtime resolvers that cache config values.
//
// 注意：这里**必须持锁**。
// `fn(r.cfg)` 是**原地修改**配置结构体，而热重载（reloadFrameworkConfig）
// 也会在 r.mu 下改写同一批字段 —— 不持锁就是数据竞争
// （写配置文件 → fsnotify → 热重载 → 与这里并发写同一结构体）。
// 写盘用的是**拷贝**，避免 SaveConfig 期间别人又在改 r.cfg。
func (r *Runtime) UpdateConfig(fn func(*core.Config)) error {
	r.mu.Lock()
	fn(r.cfg)
	cfg := *r.cfg
	r.mu.Unlock()
	r.perm.SetOwners(cfg.Owners)
	r.perm.SetAdmins(cfg.Admins)
	return SaveConfig(r.cfgPath, &cfg)
}

var _ = context.Background
var _ = time.Second
