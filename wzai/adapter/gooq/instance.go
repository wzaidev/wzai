package adaptergooq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wzai/wzai/core"
	gooq "github.com/wzaidev/gooq"
	"github.com/wzaidev/gooq/client"
	loginservice "github.com/wzaidev/gooq/client/login"
	"github.com/wzaidev/gooq/common"
	"github.com/wzaidev/gooq/common/sign"
	"github.com/wzaidev/gooq/event"
	"github.com/wzaidev/gooq/message"
)

// pcClient is the small subset of gooq's PCClient used by the adapter. It is
// an interface so tests can inject a fake client without network access.
type pcClient interface {
	Start() error
	Login(ctx context.Context, options ...client.LoginOptions) error
	Offline(ctx context.Context) error
	Close(ctx context.Context) error
	UIN() (int64, error)
	IsLoggedIn() bool

	SendGroupMessage(ctx context.Context, groupUin int64, segments []message.OutgoingSegment, options client.MessageSendOptions) (message.BotOutgoingMessageResult, error)
	SendFriendMessage(ctx context.Context, friendUin int64, segments []message.OutgoingSegment, options client.MessageSendOptions) (message.BotOutgoingMessageResult, error)
	RecallGroupMessage(ctx context.Context, groupUin, sequence int64) error
	RecallFriendMessage(ctx context.Context, friendUin, sequence int64) error

	// Lifecycle configuration normally exposed through PCClient.LoginClient.
	setExpectedUIN(expectedUIN int64) error
	configurePersistence(boundAppInfo *common.AppInfo, persist func(loginservice.SessionSnapshot) error) error
}

type realPCClient struct {
	*client.PCClient
}

func (r realPCClient) setExpectedUIN(expectedUIN int64) error {
	if r.PCClient == nil || r.PCClient.LoginClient == nil {
		return errors.New("gooq: client has no login controller")
	}
	return r.PCClient.LoginClient.SetExpectedUIN(expectedUIN)
}

func (r realPCClient) configurePersistence(boundAppInfo *common.AppInfo, persist func(loginservice.SessionSnapshot) error) error {
	if r.PCClient == nil || r.PCClient.LoginClient == nil {
		return errors.New("gooq: client has no login controller")
	}
	return r.PCClient.LoginClient.ConfigureSessionPersistence(boundAppInfo, persist)
}

type clientFactory func(
	ctx context.Context,
	cfg InstanceConfig,
	appInfo common.AppInfo,
	session *common.SessionStore,
	signer sign.SignProvider,
	options client.PCOptions,
) (pcClient, error)

func defaultClientFactory(
	ctx context.Context,
	_ InstanceConfig,
	appInfo common.AppInfo,
	session *common.SessionStore,
	signer sign.SignProvider,
	options client.PCOptions,
) (pcClient, error) {
	bot, err := gooq.NewPC(ctx, appInfo, session, signer, options)
	if err != nil {
		return nil, err
	}
	return realPCClient{PCClient: bot}, nil
}

type gooqConn struct {
	cfg     InstanceConfig
	adapter *Adapter
	logger  *slog.Logger
	actx    *core.AdapterContext
	factory clientFactory

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	stopOnce   sync.Once
	stopReason string

	mu         sync.Mutex
	cli        pcClient
	bot        *core.Bot
	online     bool
	qrURL      string
	unregister func()
	capUnsubs  []func()
	targets    map[string]core.MessageTarget
}

func newGooqConn(cfg InstanceConfig, adapter *Adapter, actx *core.AdapterContext) *gooqConn {
	ctx, cancel := context.WithCancel(context.Background())
	factory := adapter.factory
	if factory == nil {
		factory = defaultClientFactory
	}
	logger := adapter.log().With("instance", cfg.Name, "uin", cfg.Uin)
	return &gooqConn{
		cfg:     cfg,
		adapter: adapter,
		logger:  logger,
		actx:    actx,
		factory: factory,
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
}

func (c *gooqConn) log() *slog.Logger {
	if c.logger != nil {
		return c.logger
	}
	return slog.Default().With("adapter", adapterName, "instance", c.cfg.Name, "uin", c.cfg.Uin)
}

func (c *gooqConn) setQRURL(url string) {
	c.mu.Lock()
	c.qrURL = url
	c.mu.Unlock()
}

func (c *gooqConn) markOffline(reason string) {
	c.mu.Lock()
	wasOnline := c.online
	c.online = false
	bot := c.bot
	c.mu.Unlock()
	if wasOnline && bot != nil && c.actx != nil {
		c.actx.EmitBotDisconnected(bot, reason)
	}
}

// run keeps retrying login (when reconnect is enabled) until Stop cancels the
// instance context. Login errors are logged and never crash the host.
func (c *gooqConn) run() {
	defer close(c.done)
	for {
		err := c.runOnce()
		if c.ctx.Err() != nil {
			if err != nil {
				c.log().Debug("gooq connection stopped", "err", err)
			}
			return
		}
		if err != nil {
			c.log().Error("gooq login/session failed", "err", err)
		}
		c.markOffline("connection closed")
		if !c.cfg.reconnectEnabled() {
			return
		}
		wait := time.Duration(c.cfg.reconnectInterval()) * time.Second
		if wait <= 0 {
			wait = 3 * time.Second
		}
		c.log().Info("gooq reconnect scheduled", "after", wait.String())
		timer := time.NewTimer(wait)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *gooqConn) stop(reason string) {
	c.stopOnce.Do(func() {
		c.mu.Lock()
		c.stopReason = reason
		c.mu.Unlock()
		c.cancel()
		select {
		case <-c.done:
		case <-time.After(5 * time.Second):
			c.log().Warn("gooq stop timed out waiting for connection goroutine")
		}
	})
	c.markOffline(reason)
}

func (c *gooqConn) runOnce() error {
	cfg := c.cfg
	info, err := appInfoForProfile(cfg.App)
	if err != nil {
		return err
	}
	path := c.adapter.resolveSessionPath(cfg)
	session, err := loadSession(path, cfg.DeviceName)
	if err != nil {
		return fmt.Errorf("gooq: load session %s: %w", path, err)
	}
	expectedUIN := cfg.Uin
	if expectedUIN == 0 {
		expectedUIN = session.UIN
	}
	if expectedUIN == 0 {
		return errors.New("gooq: uin is required for a fresh session")
	}
	if err := session.ValidateExpectedUIN(expectedUIN); err != nil {
		return fmt.Errorf("gooq: session account mismatch: %w", err)
	}
	token, err := resolveSignToken(cfg)
	if err != nil {
		return err
	}
	signer, err := buildSigner(cfg, info, session, expectedUIN, token)
	if err != nil {
		return fmt.Errorf("gooq: signer: %w", err)
	}
	boundAppInfo, err := loadBoundAppInfo(appInfoSidecarPath(path))
	if err != nil {
		return fmt.Errorf("gooq: load appinfo sidecar: %w", err)
	}
	if err := validateBoundAppInfo(boundAppInfo, info); err != nil {
		return err
	}

	var saveMu sync.Mutex
	var saveErr error
	recordSave := func() {
		saveMu.Lock()
		defer saveMu.Unlock()
		if err := saveSession(path, session); err != nil {
			if saveErr == nil {
				saveErr = err
			}
			c.log().Error("gooq save session failed", "err", err)
		}
	}
	persist := func(snapshot loginservice.SessionSnapshot) error {
		if snapshot.Session == nil {
			return errors.New("gooq: cannot persist a nil session snapshot")
		}
		if err := saveAppInfo(appInfoSidecarPath(path), snapshot.AppInfo); err != nil {
			return err
		}
		saveMu.Lock()
		if saveErr != nil {
			err := saveErr
			saveMu.Unlock()
			return err
		}
		saveMu.Unlock()
		return saveSession(path, snapshot.Session)
	}

	offlineCh := make(chan string, 1)
	signalOffline := func(reason string) {
		select {
		case offlineCh <- reason:
		default:
		}
	}

	onEvent := func(value event.Event) {
		switch e := value.(type) {
		case event.QRCodeGeneratedEvent:
			c.setQRURL(e.URL)
			c.log().Warn("gooq please scan the QR code with QQ", "url", e.URL)
		case event.QRCodeStateQueryEvent:
			c.log().Info("gooq QR code state", "state", e.State)
		case event.BotOfflineEvent:
			reason := e.Reason
			if reason == "" {
				reason = e.Message
			}
			c.log().Warn("gooq bot offline", "reason", reason)
			signalOffline(reason)
		case event.SessionStoreUpdatedEvent:
			recordSave()
		case event.MessageReceiveEvent:
			c.handleMessageEvent(e)
		case event.MessageRecallEvent:
			c.dispatchConverted(convertRecallEvent(e))
		case event.GroupNudgeEvent:
			c.dispatchConverted(convertGroupNudgeEvent(e))
		case event.FriendNudgeEvent:
			c.dispatchConverted(convertFriendNudgeEvent(e))
		case event.GroupMemberIncreaseEvent:
			c.dispatchConverted(convertGroupMemberIncreaseEvent(e))
		case event.GroupMemberDecreaseEvent:
			c.dispatchConverted(convertGroupMemberDecreaseEvent(e))
		case event.GroupAdminChangeEvent:
			c.dispatchConverted(convertGroupAdminChangeEvent(e))
		case event.GroupDisbandEvent:
			c.dispatchConverted(convertGroupDisbandEvent(e))
		case event.GroupNameChangeEvent:
			c.dispatchConverted(convertGroupNameChangeEvent(e))
		case event.GroupMessageReactionEvent:
			c.dispatchConverted(convertGroupReactionEvent(e))
		case event.FriendRequestEvent:
			c.dispatchConverted(convertFriendRequestEvent(e))
		case event.GroupJoinRequestEvent:
			c.dispatchConverted(convertGroupJoinRequestEvent(e))
		}
	}

	maintenance := client.SessionMaintenanceOptions{
		Enabled:             cfg.SessionRenewal,
		Interval:            secondsDuration(cfg.RenewalIntervalSeconds),
		Jitter:              secondsDuration(cfg.RenewalJitterSeconds),
		DrainTimeout:        secondsDuration(cfg.RenewalDrainTimeoutSeconds),
		RenewalTimeout:      secondsDuration(cfg.RenewalTimeoutSeconds),
		VerificationTimeout: secondsDuration(cfg.VerificationTimeoutSeconds),
	}
	opts := client.PCOptions{
		OnEvent:            onEvent,
		SessionMaintenance: maintenance,
		RenewalTimeout:     secondsDuration(cfg.RenewalTimeoutSeconds),
		OnSessionMaintenanceError: func(err error) {
			reason := maintenanceErrorReason(err)
			c.log().Error("gooq session maintenance failed", "err", err, "reason", reason)
			signalOffline(reason)
		},
	}
	cli, err := c.factory(c.ctx, cfg, info, session, signer, opts)
	if err != nil {
		return fmt.Errorf("gooq: create client: %w", err)
	}
	if err := cli.setExpectedUIN(expectedUIN); err != nil {
		closeClient(cli)
		return fmt.Errorf("gooq: set expected uin: %w", err)
	}
	if err := cli.configurePersistence(boundAppInfo, persist); err != nil {
		closeClient(cli)
		return fmt.Errorf("gooq: configure session persistence: %w", err)
	}
	c.mu.Lock()
	c.cli = cli
	c.mu.Unlock()
	if c.ctx.Err() != nil {
		closeClient(cli)
		c.clearClient(cli)
		return nil
	}
	if err := cli.Start(); err != nil {
		closeClient(cli)
		c.clearClient(cli)
		return fmt.Errorf("gooq: start transport: %w", err)
	}
	loginErr := cli.Login(c.ctx, client.LoginOptions{PreloadContacts: cfg.Preload, ExpectedUIN: expectedUIN})
	if loginErr != nil {
		closeClient(cli)
		c.clearClient(cli)
		return fmt.Errorf("gooq: login: %w", loginErr)
	}
	recordSave()
	saveMu.Lock()
	persistErr := saveErr
	saveMu.Unlock()
	if persistErr != nil {
		closeClient(cli)
		c.clearClient(cli)
		return fmt.Errorf("gooq: persist session: %w", persistErr)
	}
	if c.ctx.Err() != nil {
		c.finishConnection(cli, "stopped")
		return nil
	}

	bot := c.newBot(cli, expectedUIN)
	c.attachBot(bot, cli)
	uin, _ := cli.UIN()
	if uin == 0 {
		uin = expectedUIN
	}
	c.log().Info("gooq bot online", "uin", uin, "app", cfg.App)

	var reason string
	select {
	case <-c.ctx.Done():
		reason = "stopped"
		c.mu.Lock()
		if c.stopReason != "" {
			reason = c.stopReason
		}
		c.mu.Unlock()
	case reason = <-offlineCh:
	}
	c.finishConnection(cli, reason)
	if reason != "" && reason != "stopped" && c.ctx.Err() == nil {
		return fmt.Errorf("gooq: offline: %s", reason)
	}
	return nil
}

func (c *gooqConn) clearClient(cli pcClient) {
	c.mu.Lock()
	if c.cli == cli {
		c.cli = nil
	}
	c.mu.Unlock()
}

func (c *gooqConn) newBot(cli pcClient, fallbackUIN int64) *core.Bot {
	uin := fallbackUIN
	if u, err := cli.UIN(); err == nil && u != 0 {
		uin = u
	}
	bot := &core.Bot{
		ID:      strconv.FormatInt(uin, 10),
		Adapter: adapterName,
		Online:  true,
	}
	bot.SendMessage = func(target core.MessageTarget, m *core.Message) (*core.SentMessage, error) {
		sent, err := sendMessage(context.Background(), cli, target, m)
		if err == nil && sent != nil {
			t := target
			if t.Type == "" {
				if t.GroupID != "" {
					t.Type = "group"
				} else {
					t.Type = "private"
				}
			}
			c.rememberTarget(sent.MessageID, t)
		}
		return sent, err
	}
	bot.SendAPI = func(action string, params map[string]any, out any) error {
		return c.sendAPI(cli, action, params, out)
	}
	return bot
}

func (c *gooqConn) attachBot(bot *core.Bot, cli pcClient) {
	c.mu.Lock()
	c.bot = bot
	c.online = true
	c.cli = cli
	c.mu.Unlock()
	var unreg func()
	if c.actx != nil {
		unreg = c.actx.RegisterBot(bot)
	}
	unsubs := c.registerCapabilities(bot, cli)
	c.mu.Lock()
	c.unregister = unreg
	c.capUnsubs = unsubs
	c.mu.Unlock()
}

// finishConnection removes capabilities/bot registration, persists nothing
// further and performs planned Offline + Close on the client. Safe to call
// once per connection; a concurrent Stop may also take the client.
func (c *gooqConn) finishConnection(cli pcClient, reason string) {
	c.mu.Lock()
	bot := c.bot
	unreg := c.unregister
	unsubs := c.capUnsubs
	c.bot = nil
	c.online = false
	c.unregister = nil
	c.capUnsubs = nil
	if c.cli == cli {
		c.cli = nil
	}
	c.mu.Unlock()

	if bot != nil && c.actx != nil {
		c.actx.EmitBotDisconnected(bot, reason)
	}
	for _, u := range unsubs {
		if u != nil {
			u()
		}
	}
	if unreg != nil {
		unreg()
	}
	if cli != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := cli.Offline(ctx); err != nil && c.ctx.Err() == nil {
			c.log().Warn("gooq offline failed", "err", err)
		}
		if c.ctx.Err() != nil {
			// Stop may already have timed out waiting; Closing is idempotent
			// and releases transport resources promptly.
			if err := cli.Close(ctx); err != nil {
				c.log().Debug("gooq close failed", "err", err)
			}
		}
		cancel()
	}
}

func closeClient(cli pcClient) {
	if cli == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = cli.Close(ctx)
}

func (c *gooqConn) currentBot() *core.Bot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bot
}

func (c *gooqConn) handleMessageEvent(e event.MessageReceiveEvent) {
	bot := c.currentBot()
	if bot == nil || e.Message == nil {
		return
	}
	ev := convertMessageEvent(e, bot, time.Now().Unix())
	if ev == nil {
		return
	}
	// Drop self-mirrored messages even before core's echo suppression.
	if ev.UserID == bot.ID {
		return
	}
	target := core.MessageTarget{Type: ev.MessageType, UserID: ev.UserID, GroupID: ev.GroupID}
	if ev.MessageType == "private" {
		target.UserID = ev.UserID
	}
	c.rememberTarget(ev.MessageID, target)
	if c.actx != nil {
		c.actx.Dispatch(ev)
	}
}

func (c *gooqConn) dispatchConverted(ev *core.Event) {
	if ev == nil {
		return
	}
	bot := c.currentBot()
	if bot == nil {
		return
	}
	ev.Bot = bot
	ev.BotID = bot.ID
	if c.actx != nil {
		c.actx.Dispatch(ev)
	}
}

func secondsDuration(seconds int64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

func maintenanceErrorReason(err error) string {
	var maintenanceErr *client.SessionMaintenanceError
	if errors.As(err, &maintenanceErr) && maintenanceErr.Code != "" {
		return maintenanceErr.Code
	}
	return "SESSION_MAINTENANCE_FAILED"
}

// ---- app profile / signer / token ----

func appInfoForProfile(name string) (common.AppInfo, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", profileLinux39038, "linux-39038":
		return common.AppInfoLinux39038, nil
	case profileLinux46494:
		return common.AppInfoLinux46494, nil
	case profileLinux54395:
		return common.AppInfoLinux54395, nil
	case "mac", "macos", "mac-52892":
		return common.AppInfoMac52892, nil
	case profileMac52194:
		return common.AppInfoMac52194, nil
	default:
		return common.AppInfo{}, fmt.Errorf("gooq: unknown PC application profile %q", name)
	}
}

func buildSigner(cfg InstanceConfig, info common.AppInfo, session *common.SessionStore, expectedUIN int64, token string) (sign.SignProvider, error) {
	if session == nil {
		return nil, errors.New("sign: session is required")
	}
	if err := session.ValidateExpectedUIN(expectedUIN); err != nil {
		return nil, err
	}
	qua, err := client.QUA(info)
	if err != nil {
		return nil, err
	}
	format := strings.ToLower(strings.TrimSpace(cfg.SignFormat))
	if format == "" {
		format = formatGooqV1
	}
	switch format {
	case formatGooqV1:
		if token == "" {
			return nil, fmt.Errorf("sign: %s format requires a bearer token from sign_token, sign_token_file, or env", format)
		}
		return loginservice.NewDynamicSignProvider(session, expectedUIN, func(uin int64, guid string) (sign.SignProvider, error) {
			return sign.NewGooqSignerProvider(cfg.SignURL, token, uin, guid, qua)
		})
	case formatCompatV2:
		return loginservice.NewDynamicSignProvider(session, expectedUIN, func(uin int64, guid string) (sign.SignProvider, error) {
			return sign.NewLagrangeUrlSignProvider(cfg.SignURL, token, uin, guid, qua)
		})
	case formatLegacy:
		if token == "" {
			return nil, fmt.Errorf("sign: %s format requires a bearer token from sign_token, sign_token_file, or env", format)
		}
		return sign.NewAuthenticatedLegacySignProvider(cfg.SignURL, token, info.CurrentVersion, qua)
	default:
		return nil, fmt.Errorf("sign: format must be gooq-v1, compat-v2, or legacy (got %q)", cfg.SignFormat)
	}
}

func resolveSignToken(cfg InstanceConfig) (string, error) {
	if token := strings.TrimSpace(cfg.SignToken); token != "" {
		return token, nil
	}
	if filePath := strings.TrimSpace(cfg.SignTokenFile); filePath != "" {
		file, err := os.Open(filePath)
		if err != nil {
			return "", fmt.Errorf("sign: open token file: %w", err)
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 4097))
		if err != nil {
			return "", errors.New("sign: read token file failed")
		}
		if len(data) > 4096 {
			return "", errors.New("sign: token file exceeds 4096 bytes")
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", errors.New("sign: token file is empty")
		}
		return token, nil
	}
	env := strings.TrimSpace(cfg.SignTokenEnv)
	if env == "" {
		env = defaultSignTokenEnv
	}
	return strings.TrimSpace(os.Getenv(env)), nil
}

// ---- session persistence (mirrors cmd/gooq) ----

func loadSession(path string, deviceNames ...string) (*common.SessionStore, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if len(deviceNames) > 1 {
			return nil, errors.New("client: multiple fresh-session device names")
		}
		deviceName := ""
		if len(deviceNames) == 1 {
			deviceName = deviceNames[0]
		}
		return common.EmptySessionStoreWithOptions(common.EmptySessionOptions{DeviceName: deviceName})
	}
	if err != nil {
		return nil, err
	}
	return common.SessionStoreFromJSON(string(data))
}

func saveSession(path string, session *common.SessionStore) error {
	if session == nil {
		return errors.New("gooq: nil session")
	}
	encoded, err := session.ToJSON()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writePrivateFile(path, []byte(encoded))
}

func appInfoSidecarPath(sessionPath string) string { return sessionPath + ".appinfo.json" }

func loadBoundAppInfo(path string) (*common.AppInfo, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := common.AppInfoFromJSON(string(data))
	if err != nil {
		return nil, err
	}
	return &info, nil
}

func validateBoundAppInfo(bound *common.AppInfo, requested common.AppInfo) error {
	if err := common.ValidateAppInfoBinding(bound, requested); err != nil {
		return fmt.Errorf("gooq: session AppInfo profile mismatch: %w", err)
	}
	return nil
}

func saveAppInfo(path string, info common.AppInfo) error {
	encoded, err := info.ToJSON()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writePrivateFile(path, []byte(encoded))
}

func writePrivateFile(path string, data []byte) error {
	temporary := path + ".tmp"
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	removeTemporary := true
	defer func() {
		if removeTemporary {
			_ = os.Remove(temporary)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	removeTemporary = false
	return nil
}
