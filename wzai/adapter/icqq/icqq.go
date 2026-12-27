//go:build icqq

// Package adaptericqq is a Go port of mioku-adapter-icqq.
//
// This port is built on lcgq-go — a Go QQ protocol client modeled after
// LagrangeV2/Lagrange.Core (Linux/NT protocol) and icqq (Android protocol).
//
// The adapter keeps the mioku-adapter-icqq name "icqq" so config written for
// the mioku framework ports over directly.
package adaptericqq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/wzai/wzai/core"
	lcgq "lcgq"
	lcgqcore "lcgq/core"
	lcgqevent "lcgq/event"
)

const adapterName = "icqq"

// InstanceConfig mirrors mioku-adapter-icqq's IcqqInstanceConfig.
type InstanceConfig struct {
	Uin         int64  `json:"uin"`
	Password    string `json:"password"`
	Protocol    string `json:"protocol"`      // linux, macos, windows, android_phone, android_pad, android_watch
	SignAPIAddr string `json:"sign_api_addr"` // required for android protocols
	Reconnect   *bool  `json:"reconnect"`     // auto reconnect (default true)
	IgnoreSelf  *bool  `json:"ignore_self"`   // default true
}

func parseProtocol(name string) lcgqcore.Protocol {
	switch name {
	case "windows":
		return lcgqcore.ProtocolWindows
	case "macos":
		return lcgqcore.ProtocolMacOS
	case "linux":
		return lcgqcore.ProtocolLinux
	case "android_phone", "androidphone":
		return lcgqcore.ProtocolAndroidPhone
	case "android_pad", "androidpad":
		return lcgqcore.ProtocolAndroidPad
	case "android_watch", "androidwatch":
		return lcgqcore.ProtocolAndroidWatch
	default:
		return lcgqcore.ProtocolLinux
	}
}

func init() {
	core.RegisterAdapter(core.AdapterDefinition{
		Name:       adapterName,
		Version:    "1.0.0",
		APIVersion: 1,
		Schema: &core.AdapterSchema{
			InstanceDefault: map[string]any{
				"protocol":    "linux",
				"reconnect":   true,
				"ignore_self": true,
			},
			InstanceFields: []core.AdapterField{
				{Key: "uin", Label: "QQ 号", Type: "number", Required: true},
				{Key: "password", Label: "密码", Type: "secret", Description: "留空走扫码登录"},
				{Key: "protocol", Label: "协议", Type: "select", Options: []string{"linux", "macos", "windows", "android_phone", "android_pad", "android_watch"}, Default: "linux"},
				{Key: "sign_api_addr", Label: "签名服务器地址", Type: "text", Description: "android 协议必填"},
				{Key: "reconnect", Label: "自动重连", Type: "switch", Default: true},
				{Key: "ignore_self", Label: "忽略自身消息", Type: "switch", Default: true},
			},
		},
		ValidateConfig: func(raw map[string]any) error {
			insts, ok := raw["instances"].([]any)
			if !ok || len(insts) == 0 {
				return errors.New("icqq: config.adapters.icqq.instances is required")
			}
			return nil
		},
		Create: func(ctx core.AdapterCreateContext) (core.Adapter, error) {
			raw, _ := json.Marshal(ctx.Config)
			var cfg struct {
				Instances []InstanceConfig `json:"instances"`
			}
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return nil, fmt.Errorf("icqq: bad config: %w", err)
			}
			for i := range cfg.Instances {
				if cfg.Instances[i].Protocol == "" {
					cfg.Instances[i].Protocol = "linux"
				}
			}
			return &Adapter{instances: cfg.Instances, logger: ctx.Logger}, nil
		},
	})
}

// Adapter is the wzai adapter for icqq-style QQ accounts.
type Adapter struct {
	instances []InstanceConfig
	logger    *slog.Logger

	mu      sync.Mutex
	bots    []*botConn
	closing bool
}

func (a *Adapter) Name() string { return adapterName }

func (a *Adapter) Start(actx *core.AdapterContext) error {
	// The console shares its id with the operator, so never suppress by id.
	actx.SetSuppressSelf(false)
	for i, inst := range a.instances {
		b := newBotConn(inst, i, a.logger, actx)
		a.mu.Lock()
		a.bots = append(a.bots, b)
		a.mu.Unlock()
		go b.run()
	}
	return nil
}

func (a *Adapter) Stop(reason string) error {
	a.mu.Lock()
	a.closing = true
	bots := append([]*botConn(nil), a.bots...)
	a.mu.Unlock()
	for _, b := range bots {
		b.stop(reason)
	}
	return nil
}

// Instances reports the configured instances and their online state.
func (a *Adapter) Instances() []core.AdapterInstanceInfo {
	a.mu.Lock()
	bots := append([]*botConn(nil), a.bots...)
	a.mu.Unlock()
	out := make([]core.AdapterInstanceInfo, 0, len(a.instances))
	for i, inst := range a.instances {
		info := core.AdapterInstanceInfo{
			Name: fmt.Sprintf("Bot%d", i+1),
			Uin:  inst.Uin,
		}
		if i < len(bots) {
			bots[i].mu.Lock()
			info.Online = bots[i].online
			if bots[i].bot != nil {
				info.BotID = bots[i].bot.ID
			}
			bots[i].mu.Unlock()
		}
		out = append(out, info)
	}
	return out
}

// botConn wraps one lcgq client + its registration state.
type botConn struct {
	cfg    InstanceConfig
	index  int
	logger *slog.Logger
	actx   *core.AdapterContext

	done     chan struct{}
	stopOnce sync.Once

	mu         sync.Mutex
	cli        *lcgq.Client
	bot        *core.Bot
	unregister func()
	online     bool
}

func newBotConn(cfg InstanceConfig, index int, logger *slog.Logger, actx *core.AdapterContext) *botConn {
	return &botConn{cfg: cfg, index: index, logger: logger, actx: actx, done: make(chan struct{})}
}

func (b *botConn) log() *slog.Logger {
	return b.logger.With("instance", fmt.Sprintf("Bot%d", b.index+1), "uin", b.cfg.Uin)
}

func (b *botConn) reconnectEnabled() bool {
	return b.cfg.Reconnect == nil || *b.cfg.Reconnect
}

func (b *botConn) ignoreSelf() bool {
	return b.cfg.IgnoreSelf == nil || *b.cfg.IgnoreSelf
}

func (b *botConn) run() {
	for {
		if err := b.loginOnce(); err != nil {
			b.log().Error("icqq login failed", "err", err)
		}
		select {
		case <-b.done:
			return
		default:
		}
		if !b.reconnectEnabled() {
			return
		}
		b.log().Info("icqq reconnecting", "in_ms", 3000)
		select {
		case <-b.done:
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (b *botConn) stop(reason string) {
	b.stopOnce.Do(func() {
		close(b.done)
		b.mu.Lock()
		cli := b.cli
		b.mu.Unlock()
		if cli != nil {
			cli.Dispose()
		}
		b.markOffline(reason)
	})
}

func (b *botConn) markOffline(reason string) {
	b.mu.Lock()
	wasOnline := b.online
	b.online = false
	bot := b.bot
	b.mu.Unlock()
	if wasOnline && bot != nil {
		b.actx.EmitBotDisconnected(bot, reason)
	}
}

// loginOnce creates a client, performs QR/easy login, registers events,
// and blocks until the connection ends.
func (b *botConn) loginOnce() error {
	proto := parseProtocol(b.cfg.Protocol)

	cfg := &lcgq.ClientConfig{
		Protocol:      proto,
		LogLevel:      lcgqcore.LogLevelInfo,
		SignApiAddr:   b.cfg.SignAPIAddr,
		AutoReconnect: b.reconnectEnabled(),
	}
	if err := lcgq.ValidateConfig(cfg); err != nil {
		return fmt.Errorf("icqq: %w", err)
	}

	var cli *lcgq.Client
	var err error
	if b.cfg.Uin != 0 {
		cli, err = lcgq.NewClientWithUin(b.cfg.Uin, cfg)
	} else {
		cli, err = lcgq.NewClient(cfg)
	}
	if err != nil {
		return fmt.Errorf("icqq create client: %w", err)
	}

	// Password login is only meaningful for android protocols.
	if b.cfg.Password != "" && proto.IsAndroid() {
		cli.SetPassword(b.cfg.Password)
	}

	b.mu.Lock()
	b.cli = cli
	b.mu.Unlock()

	b.registerEventHandlers(cli)

	// Login: uin==0 triggers QR login (lcgq emits BotQrCodeEvent); uin!=0
	// performs easy login (password login when SetPassword was called on android).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := cli.Login(ctx); err != nil {
		return fmt.Errorf("icqq login: %w", err)
	}
	if b.cfg.Uin == 0 {
		b.log().Info("icqq qr login in progress; scan the qr code url above")
	}

	return b.afterLogin(cli)
}

// afterLogin publishes the bot and blocks on the offline event.
func (b *botConn) afterLogin(cli *lcgq.Client) error {
	bot := &core.Bot{
		ID:      fmt.Sprintf("%d", cli.GetUin()),
		Adapter: adapterName,
		Online:  true,
	}
	bot.SendMessage = func(target core.MessageTarget, m *core.Message) (*core.SentMessage, error) {
		return b.sendMessage(cli, target, m)
	}
	bot.SendAPI = func(action string, params map[string]any, out any) error {
		return b.sendAPI(cli, action, params, out)
	}

	b.mu.Lock()
	b.bot = bot
	b.online = true
	b.mu.Unlock()

	b.unregister = b.actx.RegisterBot(bot)
	b.registerCapabilities(bot, cli)

	b.log().Info("icqq bot online", "uin", cli.GetUin())

	disconnected := make(chan string, 1)
	cli.OnOffline(func(e *lcgqevent.BotOfflineEvent) {
		select {
		case disconnected <- e.Reason:
		default:
		}
	})
	select {
	case msg := <-disconnected:
		b.markOffline(msg)
		return fmt.Errorf("icqq disconnected: %s", msg)
	case <-b.done:
		return nil
	}
}

// registerEventHandlers converts lcgq events into wzai events.
func (b *botConn) registerEventHandlers(cli *lcgq.Client) {
	ignoreSelf := b.ignoreSelf()

	cli.OnLog(func(e *lcgqevent.BotLogEvent) {
		b.log().Debug("lcgq", "tag", e.Tag, "text", e.Text)
	})

	cli.OnPrivateMessage(func(e *lcgqevent.PrivateMessageEvent) {
		if ignoreSelf && e.UserId == cli.GetUin() {
			return
		}
		b.dispatchPrivateMessage(cli, e)
	})
	cli.OnGroupMessage(func(e *lcgqevent.GroupMessageEvent) {
		if ignoreSelf && e.UserId == cli.GetUin() {
			return
		}
		b.dispatchGroupMessage(cli, e)
	})

	invoker := cli.GetBotContext().EventInvoker
	invoker.RegisterHandler(func(ev lcgqevent.Event) {
		switch e := ev.(type) {
		case *lcgqevent.BotQrCodeEvent:
			b.log().Warn("icqq please scan the QR code with QQ", "url", e.QrCodeUrl)
		case *lcgqevent.BotCaptchaEvent:
			b.log().Warn("icqq captcha required", "url", e.CaptchaUrl)
		case *lcgqevent.BotSMSEvent:
			b.log().Warn("icqq sms verification required", "phone", e.Phone)
		case *lcgqevent.BotNewDeviceVerifyEvent:
			b.log().Warn("icqq device lock — open URL to unlock", "url", e.VerifyUrl)
		case *lcgqevent.BotFriendRequestEvent:
			b.dispatchRequest("friend", "", fmt.Sprintf("%d", e.UserId), "", fmt.Sprintf("%d", e.UserId), e.Message, e)
		case *lcgqevent.BotGroupInviteNotificationEvent:
			b.dispatchRequest("group", "invite", fmt.Sprintf("%d", e.InvitorUin), fmt.Sprintf("%d", e.GroupId), "", "", e)
		case *lcgqevent.BotGroupJoinNotificationEvent:
			b.dispatchNotice("group.increase", "approve", "", fmt.Sprintf("%d", e.GroupId), fmt.Sprintf("%d", e.InvitorUin), e)
		case *lcgqevent.BotGroupMemberIncreaseEvent:
			b.dispatchNotice("group.increase", "", fmt.Sprintf("%d", e.MemberUin), fmt.Sprintf("%d", e.GroupId), fmt.Sprintf("%d", e.OperatorUin), e)
		case *lcgqevent.BotGroupMemberDecreaseEvent:
			b.dispatchNotice("group.decrease", "", fmt.Sprintf("%d", e.MemberUin), fmt.Sprintf("%d", e.GroupId), fmt.Sprintf("%d", e.OperatorUin), e)
		case *lcgqevent.BotGroupNudgeEvent:
			b.dispatchNotice("group.poke", "", fmt.Sprintf("%d", e.TargetUin), fmt.Sprintf("%d", e.GroupId), fmt.Sprintf("%d", e.SenderUin), e)
		case *lcgqevent.BotGroupRecallEvent:
			b.dispatchNotice("group.recall", "", fmt.Sprintf("%d", e.UserId), fmt.Sprintf("%d", e.GroupId), fmt.Sprintf("%d", e.OperatorUin), e)
		case *lcgqevent.BotFriendRecallEvent:
			b.dispatchNotice("friend.recall", "", fmt.Sprintf("%d", e.UserId), "", "", e)
		case *lcgqevent.BotGroupReactionEvent:
			b.dispatchNotice("group.reaction", "", fmt.Sprintf("%d", e.UserId), fmt.Sprintf("%d", e.GroupId), "", e)
		}
	})
}
