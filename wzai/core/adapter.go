package core

import (
	"log/slog"
	"sync"
)

// AdapterField describes one editable field of an adapter config (for WebUI).
type AdapterField struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Type        string   `json:"type"` // text|secret|number|switch|select|textarea
	Required    bool     `json:"required,omitempty"`
	Default     any      `json:"default,omitempty"`
	Description string   `json:"description,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
	Options     []string `json:"options,omitempty"`
}

// AdapterSchema declares the WebUI-editable shape of an adapter's config.
type AdapterSchema struct {
	// AdapterFields are top-level fields of `adapters.<name>`. Rarely used.
	AdapterFields []AdapterField `json:"adapter_fields,omitempty"`
	// InstanceFields are the per-instance fields inside `instances[]`.
	InstanceFields []AdapterField `json:"instance_fields"`
	// InstanceDefault seeds a new instance in the UI.
	InstanceDefault map[string]any `json:"instance_default,omitempty"`
}

// AdapterInstanceInfo is runtime info about one instance of a running adapter.
type AdapterInstanceInfo struct {
	Name     string `json:"name,omitempty"`
	BotID    string `json:"bot_id,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Uin      int64  `json:"uin,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	URL      string `json:"url,omitempty"`
	Online   bool   `json:"online"`
}

// InstanceReporter is an optional adapter capability for reporting instances.
type InstanceReporter interface {
	Instances() []AdapterInstanceInfo
}

// AdapterDefinition describes an adapter factory (mirrors mioku defineAdapter).
type AdapterDefinition struct {
	Name       string
	Version    string
	APIVersion int
	// Schema is an optional WebUI form schema for this adapter's config.
	Schema *AdapterSchema
	// ValidateConfig validates/normalizes the raw config map for this adapter.
	ValidateConfig func(raw map[string]any) error
	// Create builds the Adapter from its config.
	Create func(ctx AdapterCreateContext) (Adapter, error)
}

type AdapterCreateContext struct {
	Config map[string]any
	Logger *slog.Logger
}

// Adapter is a running protocol adapter.
type Adapter interface {
	Name() string
	Start(actx *AdapterContext) error
	Stop(reason string) error
}

// Gateway is a managed long-running connection of an adapter.
type Gateway interface {
	Name() string
	Start() error
	Stop(reason string) error
}

// Resource is a disposable adapter-owned resource.
type Resource interface {
	Name() string
	Dispose(reason string) error
}

// AdapterContext is given to adapters at Start.
type AdapterContext struct {
	bus          *EventBus
	caps         *CapabilityRegistry
	runtime      *RuntimeHooks
	Adapter      string
	mu           sync.Mutex
	unsubscribes []func()
	gateways     []*trackedGateway
	resources    []*trackedResource
	starting     sync.WaitGroup
	cleanupOnce  sync.Once
	// selfIDs lists bot ids owned by this adapter, used for echo suppression.
	selfIDs map[string]struct{}
	// suppressSelf enables dropping messages sent by this adapter's own
	// accounts (onebot mirrors outbound messages back as events).
	suppressSelf bool
	// disconnected tracks accounts already reported, so an explicit emit plus
	// the unregister callback do not log/report twice.
	disconnected map[string]struct{}
	// retired tracks bot ids that were disconnected or unregistered.
	// 这些账号的事件不再投递，避免把消息发给已经失效的机器人；
	// 同一账号重新连接（RegisterBot）后会重新恢复投递。
	retired map[string]struct{}
}

// trackedGateway 记录网关与其一次性停止函数，保证 Stop 只会被调用一次。
type trackedGateway struct {
	gateway Gateway
	stop    func(reason string)
}

// trackedResource 记录资源与其一次性释放函数，保证 Dispose 只会被调用一次。
type trackedResource struct {
	resource Resource
	dispose  func(reason string)
}

// RuntimeHooks are the runtime facilities exposed to adapters.
type RuntimeHooks struct {
	OnBotConnected    func(bot *Bot)
	OnBotDisconnected func(bot *Bot, reason string)
	// OnStopRequest lets an adapter request a graceful process shutdown.
	OnStopRequest func(reason string)
	// AddAdmin lets an adapter register its console user as an admin
	// (e.g. stdin's self_id gets full command rights).
	AddAdmin func(id string)
	Logger   *slog.Logger
}

// Runtime 返回适配器可用的运行时钩子（可能为 nil）。
func (c *AdapterContext) Runtime() *RuntimeHooks { return c.runtime }

func NewAdapterContext(adapter string, bus *EventBus, caps *CapabilityRegistry, hooks *RuntimeHooks) *AdapterContext {
	return &AdapterContext{
		bus:     bus,
		caps:    caps,
		runtime: hooks,
		Adapter: adapter,
		selfIDs: map[string]struct{}{},
		retired: map[string]struct{}{},
	}
}

// RegisterBot publishes a connected bot.
func (c *AdapterContext) RegisterBot(bot *Bot) func() {
	if bot == nil {
		// 空机器人没有连接语义，直接返回空注销函数。
		return func() {}
	}
	if bot.ID != "" {
		c.mu.Lock()
		c.selfIDs[bot.ID] = struct{}{}
		delete(c.disconnected, bot.ID)
		// 同一账号重新连接后恢复投递。
		delete(c.retired, bot.ID)
		c.mu.Unlock()
	}
	if c.runtime != nil && c.runtime.OnBotConnected != nil {
		c.runtime.OnBotConnected(bot)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.selfIDs, bot.ID)
			c.mu.Unlock()
			c.EmitBotDisconnected(bot, "unregistered")
		})
	}
}

// EmitBotDisconnected reports a disconnect exactly once per connection.
func (c *AdapterContext) EmitBotDisconnected(bot *Bot, reason string) {
	if bot == nil {
		return
	}
	if bot.ID != "" {
		c.mu.Lock()
		if c.disconnected == nil {
			c.disconnected = map[string]struct{}{}
		}
		if _, seen := c.disconnected[bot.ID]; seen {
			c.mu.Unlock()
			return
		}
		c.disconnected[bot.ID] = struct{}{}
		// 账号断开后不再投递它的事件，也不再通过它发送消息。
		if c.retired == nil {
			c.retired = map[string]struct{}{}
		}
		c.retired[bot.ID] = struct{}{}
		delete(c.selfIDs, bot.ID)
		c.mu.Unlock()
	}
	if c.runtime != nil && c.runtime.OnBotDisconnected != nil {
		c.runtime.OnBotDisconnected(bot, reason)
	}
}

// IsSelf reports whether id is an account owned by this adapter. Adapters use
// it to suppress their own outbound messages mirrored back as events.
func (c *AdapterContext) IsSelf(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.selfIDs[id]
	return ok
}

// SetSuppressSelf enables or disables dropping messages whose sender is one of
// this adapter's own accounts. Protocol adapters that mirror outbound messages
// (OneBot message_sent) enable it; console adapters that share the bot id with
// the operator must not.
func (c *AdapterContext) SetSuppressSelf(v bool) {
	c.mu.Lock()
	c.suppressSelf = v
	c.mu.Unlock()
}

// RegisterGateway tracks a managed connection; it is started immediately and
// stopped (reverse order) when the adapter is cleaned up.
// 返回的注销函数与 Cleanup 共用同一个一次性停止逻辑，不会重复 Stop。
func (c *AdapterContext) RegisterGateway(g Gateway) func() {
	if g == nil {
		return func() {}
	}
	entry := &trackedGateway{gateway: g}
	var once sync.Once
	entry.stop = func(reason string) {
		once.Do(func() {
			if err := g.Stop(reason); err != nil && c.Logger() != nil {
				c.Logger().Warn("gateway stop failed", "gateway", g.Name(), "err", err)
			}
			c.mu.Lock()
			for i, x := range c.gateways {
				if x == entry {
					c.gateways = append(c.gateways[:i], c.gateways[i+1:]...)
					break
				}
			}
			c.mu.Unlock()
		})
	}
	c.mu.Lock()
	c.gateways = append(c.gateways, entry)
	c.mu.Unlock()
	c.starting.Add(1)
	go func() {
		defer c.starting.Done()
		if err := g.Start(); err != nil && c.Logger() != nil {
			c.Logger().Error("gateway start failed", "gateway", g.Name(), "err", err)
		}
	}()
	return func() { entry.stop("unregistered") }
}

// RegisterResource tracks a disposable resource for teardown.
// 返回的注销函数与 Cleanup 共用同一个一次性释放逻辑，不会重复 Dispose。
func (c *AdapterContext) RegisterResource(r Resource) func() {
	if r == nil {
		return func() {}
	}
	entry := &trackedResource{resource: r}
	var once sync.Once
	entry.dispose = func(reason string) {
		once.Do(func() {
			if err := r.Dispose(reason); err != nil && c.Logger() != nil {
				c.Logger().Warn("resource dispose failed", "resource", r.Name(), "err", err)
			}
			c.mu.Lock()
			for i, x := range c.resources {
				if x == entry {
					c.resources = append(c.resources[:i], c.resources[i+1:]...)
					break
				}
			}
			c.mu.Unlock()
		})
	}
	c.mu.Lock()
	c.resources = append(c.resources, entry)
	c.mu.Unlock()
	return func() { entry.dispose("unregistered") }
}

// WaitForStarts blocks until every registered gateway finished starting.
func (c *AdapterContext) WaitForStarts() { c.starting.Wait() }

// StopSelf asks the runtime to stop the whole bot. Adapters use it when their
// input source is exhausted (console EOF) so the process can exit instead of
// staying alive with no way to receive events.
func (c *AdapterContext) StopSelf(reason string) {
	if c.runtime != nil && c.runtime.OnStopRequest != nil {
		c.runtime.OnStopRequest(reason)
	}
}

// Dispatch dispatches an event onto the bus and attaches the reply helper.
// Events sent by one of this adapter's own accounts are dropped when echo
// suppression is enabled (self-mirrored sends).
// 已经断线/注销的账号（retired）的事件不再投递。
func (c *AdapterContext) Dispatch(ev *Event) {
	if ev == nil {
		return
	}
	if ev.Adapter == "" {
		ev.Adapter = c.Adapter
	}
	if c.botRetired(ev.Bot) {
		// 账号已经断开：不再把事件投递出去。
		return
	}
	if ev.Kind == KindMessage && ev.Adapter == c.Adapter {
		// 发送者 ID 既可能放在 Event.UserID，也可能只放在 Sender.UserID。
		sender := ev.UserID
		if sender == "" {
			sender = ev.Sender.UserID
		}
		if sender != "" {
			c.mu.Lock()
			suppress := c.suppressSelf
			_, isSelf := c.selfIDs[sender]
			c.mu.Unlock()
			if suppress && isSelf {
				return
			}
		}
	}
	attachReplier(ev, c)
	if c.bus == nil {
		// 没有事件总线时直接丢弃，避免空指针。
		return
	}
	c.bus.Dispatch(ev)
}

// DispatchRaw dispatches without self-echo suppression (internal events).
// 内部事件不受“账号已注销”限制。
func (c *AdapterContext) DispatchRaw(ev *Event) {
	if ev == nil {
		return
	}
	if ev.Adapter == "" {
		ev.Adapter = c.Adapter
	}
	attachReplier(ev, c)
	if c.bus == nil {
		return
	}
	c.bus.Dispatch(ev)
}

// botRetired 判断事件携带的机器人是否已经断线/注销。
func (c *AdapterContext) botRetired(bot *Bot) bool {
	if bot == nil || bot.ID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.retired[bot.ID]
	return ok
}

// Listen subscribes the adapter to bus routes.
func (c *AdapterContext) Listen(route string, h Handler) func() {
	if c.bus == nil {
		return func() {}
	}
	u := c.bus.Register(route, h, "adapter:"+c.Adapter, 100)
	c.mu.Lock()
	c.unsubscribes = append(c.unsubscribes, u)
	c.mu.Unlock()
	return u
}

// RegisterCapability registers a capability handler.
func (c *AdapterContext) RegisterCapability(cap Capability, target CapabilityTarget, h CapabilityHandler) func() {
	if c.caps == nil {
		return func() {}
	}
	if target.Adapter == "" {
		target.Adapter = c.Adapter
	}
	u := c.caps.Register(cap, target, h)
	c.mu.Lock()
	c.unsubscribes = append(c.unsubscribes, u)
	c.mu.Unlock()
	return u
}

func (c *AdapterContext) Capabilities() *CapabilityRegistry { return c.caps }

func (c *AdapterContext) Logger() *slog.Logger {
	if c.runtime != nil {
		return c.runtime.Logger
	}
	return slog.Default()
}

// Cleanup removes all subscriptions registered via Listen/RegisterCapability,
// stops resources and gateways in reverse order. Called by the runtime when
// the adapter is stopped. 重复调用安全，资源与网关不会被停止两次。
func (c *AdapterContext) Cleanup() {
	c.cleanupOnce.Do(func() {
		c.mu.Lock()
		unsubs := c.unsubscribes
		resources := c.resources
		gateways := c.gateways
		c.unsubscribes, c.resources, c.gateways = nil, nil, nil
		c.mu.Unlock()
		for i := len(unsubs) - 1; i >= 0; i-- {
			func() {
				defer func() { _ = recover() }()
				unsubs[i]()
			}()
		}
		for i := len(resources) - 1; i >= 0; i-- {
			resources[i].dispose("adapter stopped")
		}
		for i := len(gateways) - 1; i >= 0; i-- {
			gateways[i].stop("adapter stopped")
		}
	})
}

func attachReplier(ev *Event, c *AdapterContext) {
	if ev == nil {
		return
	}
	bot := ev.Bot
	if bot == nil {
		return
	}
	ev.replier = func(e *Event, m *Message, quote bool) (*SentMessage, error) {
		// 账号在事件派发之后断线/注销：不再通过它发送消息。
		if c != nil && c.botRetired(bot) {
			return nil, ErrNoBot
		}
		return replyViaBot(bot, e, m, quote)
	}
}

// replyViaBot 通过机器人把消息发回事件来源。
// quote=true 时会复制一份消息再插入引用段，避免改写调用方持有的消息对象。
func replyViaBot(bot *Bot, e *Event, m *Message, quote bool) (*SentMessage, error) {
	if bot == nil {
		return nil, ErrNoBot
	}
	if bot.SendMessage == nil {
		return nil, ErrBotUnavailable
	}
	if e == nil {
		return nil, ErrNoBot
	}
	if m == nil {
		m = &Message{}
	}
	if quote && e.MessageID != "" {
		segs := make([]Segment, 0, len(m.Segments)+1)
		segs = append(segs, S.Reply(e.MessageID))
		segs = append(segs, m.Segments...)
		m = &Message{Segments: segs, Raw: m.Raw}
	}
	t := MessageTarget{Type: e.MessageType, UserID: e.UserID, GroupID: e.GroupID}
	if t.Type == "" {
		if e.GroupID != "" {
			t.Type = "group"
		} else {
			t.Type = "private"
		}
	}
	return bot.SendMessage(t, m)
}

// AdapterFactory is the registration signature for adapters (builtin or external).
var (
	adapterMu       sync.RWMutex
	adapterRegistry = map[string]AdapterDefinition{}
)

// RegisterAdapter makes an adapter available under its definition name.
func RegisterAdapter(def AdapterDefinition) {
	adapterMu.Lock()
	adapterRegistry[def.Name] = def
	adapterMu.Unlock()
}

func GetAdapterDefinition(name string) (AdapterDefinition, bool) {
	adapterMu.RLock()
	defer adapterMu.RUnlock()
	d, ok := adapterRegistry[name]
	return d, ok
}

func ListAdapterDefinitions() []string {
	adapterMu.RLock()
	defer adapterMu.RUnlock()
	out := make([]string, 0, len(adapterRegistry))
	for n := range adapterRegistry {
		out = append(out, n)
	}
	return out
}
