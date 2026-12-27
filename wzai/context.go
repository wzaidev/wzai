package wzai

import (
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/wzai/wzai/core"
	servicewebui "github.com/wzai/wzai/service/webui"
)

// Context (WZContext) is provided to each plugin in Setup (mioku MiokuContext equivalent).
type Context struct {
	runtime    *Runtime
	pluginName string
	priority   int
	manifest   *PluginManifest

	disposers []func()
	timers    []*time.Timer
}

func newContext(r *Runtime, name string, priority int) *Context {
	return &Context{runtime: r, pluginName: name, priority: priority}
}

func (c *Context) PluginName() string { return c.pluginName }
func (c *Context) Logger() *slog.Logger {
	return c.runtime.logger.With("plugin", c.pluginName)
}
func (c *Context) Config() *core.Config { return c.runtime.cfg }

// Handle registers an event handler. Prefix the route with "!" to bypass
// cross-adapter dedup for events matched by this handler's route.
func (c *Context) Handle(route string, h core.Handler) func() {
	if strings.HasPrefix(route, "!") {
		route = strings.TrimPrefix(route, "!")
		wrapped := h
		h = func(e *core.Event) {
			e.DedupBypass = true
			wrapped(e)
		}
	}
	u := c.runtime.bus.Register(route, h, "plugin:"+c.pluginName, c.priority)
	c.disposers = append(c.disposers, u)
	return u
}

// On registers a handler with the plugin's default priority on one or more
// routes (sugar for repeated Handle calls).
func (c *Context) On(routes []string, h core.Handler) func() {
	unsubs := make([]func(), 0, len(routes))
	for _, r := range routes {
		unsubs = append(unsubs, c.Handle(r, h))
	}
	return func() {
		for _, u := range unsubs {
			u()
		}
	}
}

// Command registers a declarative command (mioku ctx.command). Commands are
// matched before route handlers and consume the message on match.
func (c *Context) Command(cmd *core.Command) func() {
	if cmd == nil {
		return func() {}
	}
	if cmd.Priority == 0 {
		cmd.Priority = c.priority
	}
	u := c.runtime.commands.Register(c.pluginName, cmd)
	c.disposers = append(c.disposers, u)
	return u
}

// Commands exposes the shared registry (advanced use).
func (c *Context) Commands() *core.CommandManager { return c.runtime.commands }

// OnBotConnected / OnBotDisconnected subscribe to bot lifecycle.
func (c *Context) OnBotConnected(h func(bot *core.Bot)) func() {
	return c.Handle("bot:connected", func(e *core.Event) { h(e.Bot) })
}
func (c *Context) OnBotDisconnected(h func(bot *core.Bot, reason string)) func() {
	return c.Handle("bot:disconnected", func(e *core.Event) { h(e.Bot, "") })
}

// Cron schedules a job (6-field cron with seconds); auto-stopped on unload.
func (c *Context) Cron(spec string, job func()) cron.EntryID {
	id, err := c.runtime.Schedule(spec, job)
	if err != nil {
		c.Logger().Error("cron schedule failed", "spec", spec, "err", err)
		return 0
	}
	c.disposers = append(c.disposers, func() { c.runtime.RemoveSchedule(id) })
	return id
}

// SetTimeout runs fn after d; cancelled automatically when the plugin unloads.
// Returns a stop func.
func (c *Context) SetTimeout(d time.Duration, fn func()) func() {
	var t *time.Timer
	stopped := false
	t = time.AfterFunc(d, func() {
		if stopped {
			return
		}
		defer func() { _ = recover() }()
		fn()
	})
	c.timers = append(c.timers, t)
	c.disposers = append(c.disposers, func() { stopped = true; t.Stop() })
	return func() { stopped = true; t.Stop() }
}

// AddService registers a runtime service under this plugin's ownership.
func (c *Context) AddService(name string, api any, cover bool) error {
	if err := c.runtime.RegisterService(name, api, cover); err != nil {
		return err
	}
	c.disposers = append(c.disposers, func() {
		c.runtime.svcMu.Lock()
		delete(c.runtime.services, name)
		c.runtime.svcMu.Unlock()
	})
	return nil
}

// GetService fetches a service API by name (nil,false when absent).
func (c *Context) GetService(name string) (any, bool) { return c.runtime.GetService(name) }

// RequireService fetches a service or returns a descriptive error.
func (c *Context) RequireService(name string) (any, error) {
	if v, ok := c.runtime.GetService(name); ok && v != nil {
		return v, nil
	}
	return nil, errors.New("plugin " + c.pluginName + " requires service " + name + " (not registered)")
}

// Bot returns the first connected bot (mioku ctx.bot).
func (c *Context) Bot() *core.Bot    { return c.runtime.FirstBot() }
func (c *Context) Bots() []*core.Bot { return c.runtime.Bots() }

// PickBot returns the bot that should answer an event, preferring the event's
// own bot, then an @-mentioned account, then any online bot.
func (c *Context) PickBot(e *core.Event) *core.Bot {
	if e != nil && e.Bot != nil {
		for _, b := range c.runtime.Bots() {
			if b == e.Bot {
				return b
			}
		}
	}
	for _, at := range e.At {
		for _, b := range c.runtime.Bots() {
			if b.ID == at {
				return b
			}
		}
	}
	return c.runtime.FirstBot()
}

// Segment builder namespace.
func (c *Context) Segment() core.SegmentBuilder { return core.SegmentBuilder{} }

// CreateCmd parses a command string (mioku ctx.createCmd).
func (c *Context) CreateCmd(input, prefix string) core.Cmd { return core.CreateCmd(input, prefix) }

// Match applies match rules against an event (mioku ctx.match).
func (c *Context) Match(e *core.Event, quote bool, rules ...core.MatchRule) (bool, any) {
	return core.Match(e, quote, rules...)
}

// Text returns the trimmed text content of an event.
func (c *Context) Text(e *core.Event, trim bool) string {
	t := ""
	if e.Message != nil {
		t = e.Message.Text()
	} else {
		t = e.RawMessage
	}
	if trim {
		return strings.TrimSpace(t)
	}
	return t
}

// CreateStore opens a JSON store in this plugin's data dir.
func (c *Context) CreateStore(filename string, defaults map[string]any) (*core.Store, error) {
	return core.NewStore(c.runtime.DataDir(c.pluginName)+"/"+filename, defaults)
}

// Permission checks (mioku ctx.isOwner etc.).
func (c *Context) IsOwner(userID string) bool        { return c.runtime.cfg.IsOwner(userID) }
func (c *Context) IsAdmin(userID string) bool        { return c.runtime.cfg.IsAdmin(userID) }
func (c *Context) IsOwnerOrAdmin(userID string) bool { return c.runtime.cfg.IsOwnerOrAdmin(userID) }
func (c *Context) IsGroupMsg(e *core.Event) bool     { return e.MessageType == "group" }
func (c *Context) IsPrivateMsg(e *core.Event) bool   { return e.MessageType == "private" }

// Role returns the role of the event's sender (master/owner/admin/member).
func (c *Context) Role(e *core.Event) core.Role { return c.runtime.perm.RoleOf(e) }

// HasRight: only owners/admins pass.
func (c *Context) HasRight(e *core.Event) bool {
	return c.runtime.perm.RoleOf(e).Level() >= core.RoleAdmin.Level()
}

// WaitFor blocks until the sender's next message (karin ctx()/koishi prompt).
// Returns nil on timeout.
func (c *Context) WaitFor(e *core.Event, timeout time.Duration) *core.Event {
	return c.runtime.waiters.WaitFor(e.UserSessionID(), core.WaitOptions{Timeout: timeout})
}

// WaitForMatch is WaitFor with a content predicate.
func (c *Context) WaitForMatch(e *core.Event, timeout time.Duration, match func(*core.Event) bool) *core.Event {
	return c.runtime.waiters.WaitFor(e.UserSessionID(), core.WaitOptions{Timeout: timeout, Filter: match})
}

// Prompt asks a question and returns the reply text ("" on timeout).
func (c *Context) Prompt(e *core.Event, question string, timeout time.Duration) string {
	if question != "" {
		_, _ = e.Reply(question, true)
	}
	next := c.WaitFor(e, timeout)
	if next == nil {
		return ""
	}
	if next.Message != nil {
		return strings.TrimSpace(next.Message.Text())
	}
	return strings.TrimSpace(next.RawMessage)
}

// UpdateConfig mutates the framework config and persists it.
func (c *Context) UpdateConfig(fn func(*core.Config)) error {
	return c.runtime.UpdateConfig(fn)
}

// Restart requests a process restart (persisting a marker then delegating to
// Options.OnRestart). The originating chat is notified after the next start.
func (c *Context) Restart(e *core.Event, reason string) error {
	return c.runtime.RequestRestart(e, reason)
}

// NotifyOwners sends a message to every configured owner.
func (c *Context) NotifyOwners(input any) int {
	sent := 0
	bot := c.runtime.FirstBot()
	if bot == nil {
		return 0
	}
	for _, o := range c.runtime.cfg.Owners {
		if _, err := bot.SendToUser(core.ToString(o), input); err == nil {
			sent++
		}
	}
	return sent
}

// NotifyAdmins sends a message to every configured admin.
func (c *Context) NotifyAdmins(input any) int {
	sent := 0
	bot := c.runtime.FirstBot()
	if bot == nil {
		return 0
	}
	for _, a := range c.runtime.cfg.Admins {
		if _, err := bot.SendToUser(core.ToString(a), input); err == nil {
			sent++
		}
	}
	return sent
}

// OnDispose registers an extra cleanup run when the plugin unloads.
func (c *Context) OnDispose(fn func()) { c.disposers = append(c.disposers, fn) }

// Plugins returns the plugin manager facade.
func (c *Context) Plugins() *PluginManager { return &PluginManager{r: c.runtime} }

// RecentLogs returns up to n recent framework log lines (oldest first).
func (c *Context) RecentLogs(n int) []string {
	if c.runtime.logRing == nil {
		return nil
	}
	return c.runtime.logRing.Recent(n)
}

// AdapterNames lists registered adapter definitions.
func (c *Context) AdapterNames() []string { return core.ListAdapterDefinitions() }

// AdapterRunning reports whether an adapter is currently running.
func (c *Context) AdapterRunning(name string) bool { return c.runtime.AdapterRunning(name) }

// AdapterInstances returns live instance info for an adapter.
func (c *Context) AdapterInstances(name string) []core.AdapterInstanceInfo {
	return c.runtime.AdapterInstances(name)
}

// PluginInfo describes a loaded plugin.
func (c *Context) PluginInfo(name string) (wzaiPluginInfo, bool) {
	c.runtime.pluginMu.Lock()
	defer c.runtime.pluginMu.Unlock()
	e, ok := c.runtime.plugins[name]
	if !ok {
		return wzaiPluginInfo{}, false
	}
	return wzaiPluginInfo{
		Name: e.plugin.Name, Version: e.plugin.Version,
		Description: e.plugin.Description, Priority: e.plugin.Priority,
	}, true
}

// wzaiPluginInfo is a read-only view of a loaded plugin.
type wzaiPluginInfo struct {
	Name        string
	Version     string
	Description string
	Priority    int
}

// ---- webui integration ----

// RegisterWebUIPage registers a plugin page in the webui menu; automatically
// unregistered when the plugin unloads.
func (c *Context) RegisterWebUIPage(p servicewebui.PluginPage) error {
	if p.Plugin == "" {
		p.Plugin = c.pluginName
	}
	svc, ok := c.GetService("webui")
	if !ok {
		return nil // webui disabled
	}
	web, ok := svc.(*servicewebui.Service)
	if !ok {
		return nil
	}
	unreg := web.RegisterPage(p)
	c.disposers = append(c.disposers, unreg)
	return nil
}

// FileMgr returns the shared file manager (nil when webui disabled).
func (c *Context) FileMgr() *servicewebui.FileManager {
	if svc, ok := c.GetService("webui"); ok {
		if w, ok := svc.(*servicewebui.Service); ok {
			return w.FileMgr
		}
	}
	return nil
}

// CacheMgr returns the shared cache manager (nil when webui disabled).
func (c *Context) CacheMgr() *servicewebui.CacheManager {
	if svc, ok := c.GetService("webui"); ok {
		if w, ok := svc.(*servicewebui.Service); ok {
			return w.CacheMgr
		}
	}
	return nil
}

// CacheSet/CacheGet are convenience wrappers over CacheMgr with plugin-namespaced keys.
func (c *Context) CacheSet(key string, value any, ttl time.Duration) {
	if m := c.CacheMgr(); m != nil {
		m.Set(c.pluginName+":"+key, value, ttl)
	}
}

func (c *Context) CacheGet(key string) (any, bool) {
	if m := c.CacheMgr(); m != nil {
		return m.Get(c.pluginName + ":" + key)
	}
	return nil, false
}

func (c *Context) CacheDelete(key string) {
	if m := c.CacheMgr(); m != nil {
		m.Delete(c.pluginName + ":" + key)
	}
}

// dispose runs all plugin-owned cleanups in reverse.
func (c *Context) dispose() {
	for _, t := range c.timers {
		t.Stop()
	}
	c.timers = nil
	for i := len(c.disposers) - 1; i >= 0; i-- {
		func() {
			defer func() { _ = recover() }()
			c.disposers[i]()
		}()
	}
	c.disposers = nil
}

// PluginManager mirrors mioku ctx.plugins.
type PluginManager struct{ r *Runtime }

func (m *PluginManager) List() []string { return m.r.ListPlugins() }
func (m *PluginManager) Disable(name string) error {
	return m.r.unloadPlugin(name)
}
func (m *PluginManager) Enable(name string) error { return m.r.reloadPlugin(name) }
func (m *PluginManager) Reload(name string) error { return m.r.reloadPlugin(name) }
func (m *PluginManager) IsLoaded(name string) bool {
	for _, n := range m.r.ListPlugins() {
		if n == name {
			return true
		}
	}
	return false
}
