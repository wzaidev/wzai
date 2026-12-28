package adaptergooq

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wzai/wzai/core"
	"github.com/wzaidev/gooq/client"
	loginservice "github.com/wzaidev/gooq/client/login"
	"github.com/wzaidev/gooq/common"
	"github.com/wzaidev/gooq/common/sign"
	gooqevent "github.com/wzaidev/gooq/event"
	gooqmessage "github.com/wzaidev/gooq/message"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestAdapterRegisteredSchemaAndValidation(t *testing.T) {
	def, ok := core.GetAdapterDefinition("gooq")
	if !ok {
		t.Fatal("gooq adapter is not registered")
	}
	if def.Name != "gooq" || def.Schema == nil {
		t.Fatalf("unexpected definition: %+v", def)
	}
	keys := map[string]bool{}
	for _, f := range def.Schema.InstanceFields {
		keys[f.Key] = true
	}
	for _, want := range []string{
		"name", "uin", "app", "session_path", "device_name", "sign_url",
		"sign_token", "sign_token_file", "sign_token_env", "sign_format",
		"preload", "session_renewal", "reconnect",
	} {
		if !keys[want] {
			t.Errorf("schema missing field %q", want)
		}
	}

	t.Setenv("GOOQ_SIGN_TOKEN", "")
	base := func() map[string]any {
		return map[string]any{
			"name":       "main",
			"uin":        10001,
			"sign_url":   "http://127.0.0.1:8080",
			"sign_token": "token",
		}
	}
	with := func(over map[string]any) map[string]any {
		m := base()
		for k, v := range over {
			if v == nil {
				delete(m, k)
			} else {
				m[k] = v
			}
		}
		return map[string]any{"instances": []any{m}}
	}

	invalid := []struct {
		name string
		raw  map[string]any
	}{
		{"empty", map[string]any{}},
		{"no instances", map[string]any{"instances": []any{}}},
		{"missing name", with(map[string]any{"name": nil})},
		{"missing uin", with(map[string]any{"uin": nil})},
		{"zero uin", with(map[string]any{"uin": int64(0)})},
		{"missing sign_url", with(map[string]any{"sign_url": nil})},
		{"bad sign_url", with(map[string]any{"sign_url": "ftp://example"})},
		{"bad app", with(map[string]any{"app": "windows"})},
		{"bad sign_format", with(map[string]any{"sign_format": "v2"})},
		{"session path escape", with(map[string]any{"session_path": "../outside.json"})},
		{"duplicate name", map[string]any{"instances": []any{base(), base()}}},
	}
	for _, tc := range invalid {
		if err := def.ValidateConfig(tc.raw); err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}

	if err := def.ValidateConfig(with(nil)); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if err := def.ValidateConfig(with(map[string]any{"sign_token": nil})); err != nil {
		t.Fatalf("token resolved from env/file should be accepted during config validation: %v", err)
	}
	if err := def.ValidateConfig(with(map[string]any{"sign_format": "compat-v2", "sign_token": nil})); err != nil {
		t.Fatalf("compat-v2 without token should be accepted: %v", err)
	}
	if err := def.ValidateConfig(with(map[string]any{"sign_token": nil, "sign_token_file": "C:/secret/token"})); err != nil {
		t.Fatalf("token file config rejected: %v", err)
	}
	if err := def.ValidateConfig(with(map[string]any{"session_path": "/var/lib/wzai/qq/session.json"})); err != nil {
		t.Fatalf("absolute session path rejected: %v", err)
	}

	created, err := def.Create(core.AdapterCreateContext{Config: with(map[string]any{"app": nil, "sign_format": nil}), Logger: testLogger()})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	a, ok := created.(*Adapter)
	if !ok || len(a.instances) != 1 {
		t.Fatalf("created = %#v", created)
	}
	inst := a.instances[0]
	if inst.App != profileLinux39038 || inst.SignFormat != formatGooqV1 || inst.SignTokenEnv != defaultSignTokenEnv {
		t.Fatalf("defaults not applied: %+v", inst)
	}
	infos := a.Instances()
	if len(infos) != 1 || infos[0].Name != "main" || infos[0].Uin != 10001 || infos[0].Online {
		t.Fatalf("instances = %+v", infos)
	}
}

func TestStartMissingSignerAndBadSession(t *testing.T) {
	t.Setenv("GOOQ_SIGN_TOKEN", "")
	actx, _, _ := newTestAdapterContext(nil)
	baseDir := t.TempDir()

	t.Run("missing token", func(t *testing.T) {
		a := &Adapter{
			baseDir: baseDir,
			logger:  testLogger(),
			instances: []InstanceConfig{{
				Name: "a", Uin: 10001, App: "linux", SignURL: "http://127.0.0.1:8080", SignFormat: "gooq-v1",
			}},
		}
		err := a.Start(actx)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "token") {
			t.Fatalf("Start error = %v, want missing token error", err)
		}
	})

	t.Run("missing sign_url", func(t *testing.T) {
		a := &Adapter{
			baseDir: baseDir,
			logger:  testLogger(),
			instances: []InstanceConfig{{
				Name: "a", Uin: 10001, App: "linux", SignToken: "tok",
			}},
		}
		err := a.Start(actx)
		if err == nil || !strings.Contains(err.Error(), "sign_url") {
			t.Fatalf("Start error = %v, want sign_url error", err)
		}
	})

	t.Run("corrupt session", func(t *testing.T) {
		path := filepath.Join(baseDir, "broken.json")
		if err := os.WriteFile(path, []byte("not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		a := &Adapter{
			baseDir: baseDir,
			logger:  testLogger(),
			instances: []InstanceConfig{{
				Name: "a", Uin: 10001, App: "linux", SignURL: "http://127.0.0.1:8080",
				SignFormat: "gooq-v1", SignToken: "tok", SessionPath: path,
			}},
		}
		err := a.Start(actx)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "session") {
			t.Fatalf("Start error = %v, want session error", err)
		}
	})
}

// ---- fake gooq client ----

type sendCall struct {
	id       int64
	segments []gooqmessage.OutgoingSegment
}

type recallCall struct {
	id  int64
	seq int64
}

type fakeClient struct {
	mu sync.Mutex

	uin         int64
	loggedIn    bool
	startErr    error
	loginErr    error
	offlineErr  error
	closeErr    error
	expectedErr error

	expectedUIN int64
	bound       *common.AppInfo
	persist     func(loginservice.SessionSnapshot) error

	offlineCalls int
	closeCalls   int
	loginCalls   int

	sendResult    gooqmessage.BotOutgoingMessageResult
	sendErr       error
	groupSends    []sendCall
	friendSends   []sendCall
	recallErr     error
	groupRecalls  []recallCall
	friendRecalls []recallCall

	onLogin func()
}

func (f *fakeClient) Start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startErr
}

func (f *fakeClient) Login(ctx context.Context, options ...client.LoginOptions) error {
	f.mu.Lock()
	f.loginCalls++
	err := f.loginErr
	hook := f.onLogin
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.loggedIn = true
	f.mu.Unlock()
	return nil
}

func (f *fakeClient) Offline(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offlineCalls++
	f.loggedIn = false
	return f.offlineErr
}

func (f *fakeClient) Close(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCalls++
	f.loggedIn = false
	return f.closeErr
}

func (f *fakeClient) UIN() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uin, nil
}

func (f *fakeClient) IsLoggedIn() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loggedIn
}

func (f *fakeClient) SendGroupMessage(ctx context.Context, groupUin int64, segments []gooqmessage.OutgoingSegment, options client.MessageSendOptions) (gooqmessage.BotOutgoingMessageResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupSends = append(f.groupSends, sendCall{id: groupUin, segments: segments})
	if f.sendErr != nil {
		return gooqmessage.BotOutgoingMessageResult{}, f.sendErr
	}
	return f.sendResult, nil
}

func (f *fakeClient) SendFriendMessage(ctx context.Context, friendUin int64, segments []gooqmessage.OutgoingSegment, options client.MessageSendOptions) (gooqmessage.BotOutgoingMessageResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.friendSends = append(f.friendSends, sendCall{id: friendUin, segments: segments})
	if f.sendErr != nil {
		return gooqmessage.BotOutgoingMessageResult{}, f.sendErr
	}
	return f.sendResult, nil
}

func (f *fakeClient) RecallGroupMessage(ctx context.Context, groupUin, sequence int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupRecalls = append(f.groupRecalls, recallCall{id: groupUin, seq: sequence})
	return f.recallErr
}

func (f *fakeClient) RecallFriendMessage(ctx context.Context, friendUin, sequence int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.friendRecalls = append(f.friendRecalls, recallCall{id: friendUin, seq: sequence})
	return f.recallErr
}

func (f *fakeClient) setExpectedUIN(expectedUIN int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expectedUIN = expectedUIN
	return f.expectedErr
}

func (f *fakeClient) configurePersistence(boundAppInfo *common.AppInfo, persist func(loginservice.SessionSnapshot) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bound = boundAppInfo
	f.persist = persist
	return nil
}

type fakeFactory struct {
	mu      sync.Mutex
	client  *fakeClient
	calls   int
	inst    InstanceConfig
	opts    client.PCOptions
	session *common.SessionStore
	signer  sign.SignProvider
	err     error
}

func (f *fakeFactory) create(ctx context.Context, cfg InstanceConfig, appInfo common.AppInfo, session *common.SessionStore, signer sign.SignProvider, options client.PCOptions) (pcClient, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.inst = cfg
	f.opts = options
	f.session = session
	f.signer = signer
	if f.err != nil {
		return nil, f.err
	}
	return f.client, nil
}

func (f *fakeFactory) getOptions() client.PCOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opts
}

func newTestAdapterContext(hooks *core.RuntimeHooks) (*core.AdapterContext, *core.EventBus, *core.CapabilityRegistry) {
	logger := testLogger()
	if hooks == nil {
		hooks = &core.RuntimeHooks{Logger: logger}
	}
	if hooks.Logger == nil {
		hooks.Logger = logger
	}
	bus := core.NewEventBus(logger)
	caps := core.NewCapabilityRegistry()
	return core.NewAdapterContext("gooq", bus, caps, hooks), bus, caps
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition did not become true before timeout")
}

func boolPtr(v bool) *bool { return &v }

func newFakeAdapter(t *testing.T, fake *fakeClient) (*Adapter, *fakeFactory) {
	t.Helper()
	factory := &fakeFactory{client: fake}
	a := &Adapter{
		baseDir: t.TempDir(),
		logger:  testLogger(),
		factory: factory.create,
		instances: []InstanceConfig{{
			Name:        "main",
			Uin:         12345,
			App:         "linux-54395",
			SignURL:     "http://127.0.0.1:8080",
			SignToken:   "secret",
			SignFormat:  "gooq-v1",
			SessionPath: "gooq/main/session.json",
			Reconnect:   boolPtr(false),
		}},
	}
	return a, factory
}

func TestFakeLifecycleStartSendCapabilitiesAndIdempotentStop(t *testing.T) {
	fake := &fakeClient{uin: 12345, sendResult: gooqmessage.BotOutgoingMessageResult{Sequence: 777}}
	connected := make(chan *core.Bot, 4)
	disconnected := make(chan string, 4)
	hooks := &core.RuntimeHooks{
		Logger: testLogger(),
		OnBotConnected: func(b *core.Bot) {
			connected <- b
		},
		OnBotDisconnected: func(b *core.Bot, reason string) {
			disconnected <- reason
		},
	}
	actx, bus, caps := newTestAdapterContext(hooks)
	a, factory := newFakeAdapter(t, fake)
	if err := a.Start(actx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	var bot *core.Bot
	select {
	case bot = <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("bot did not connect")
	}
	if bot.ID != "12345" || bot.Adapter != "gooq" || !bot.Online {
		t.Fatalf("bot = %+v", bot)
	}
	fake.mu.Lock()
	if fake.expectedUIN != 12345 {
		t.Errorf("expectedUIN = %d", fake.expectedUIN)
	}
	if fake.persist == nil {
		t.Error("persist callback was not configured")
	}
	fake.mu.Unlock()

	infos := a.Instances()
	if len(infos) != 1 || !infos[0].Online || infos[0].BotID != "12345" || infos[0].Uin != 12345 {
		t.Fatalf("instances = %+v", infos)
	}
	if _, err := os.Stat(filepath.Join(a.baseDir, "data", "gooq", "main", "session.json")); err != nil {
		t.Fatalf("session file not saved after login: %v", err)
	}

	// QR code URL is logged/stored and queryable via LastQRCode and bot.status.
	opts := factory.getOptions()
	if opts.OnEvent == nil {
		t.Fatal("OnEvent not installed")
	}
	opts.OnEvent(gooqevent.QRCodeGeneratedEvent{URL: "https://qr.example/main"})
	if got := a.LastQRCode("main"); got != "https://qr.example/main" {
		t.Fatalf("LastQRCode = %q", got)
	}

	// Message event dispatch through the adapter context.
	eventCh := make(chan *core.Event, 1)
	bus.Register("message.group", func(ev *core.Event) { eventCh <- ev }, "test", 0)
	botUin := int64(12345)
	opts.OnEvent(gooqevent.MessageReceiveEvent{Message: &gooqmessage.BotIncomingMessage{
		Scene: gooqmessage.MessageSceneGroup, PeerUIN: 999000, SenderUIN: 2000, Sequence: 55, Timestamp: 1710000000,
		ExtraInfo: &gooqmessage.ExtraInfo{Nick: "nick", GroupCard: "card", Role: gooqmessage.GroupMemberRoleOwner},
		Segments: []gooqmessage.IncomingSegment{
			&gooqmessage.IncomingText{Text: "hello"},
			&gooqmessage.IncomingMention{UIN: &botUin, Name: "@bot"},
		},
	}})
	var ev *core.Event
	select {
	case ev = <-eventCh:
	case <-time.After(2 * time.Second):
		t.Fatal("message event not dispatched")
	}
	if ev.Sender.Role != "owner" || ev.Sender.Card != "card" || ev.GroupID != "999000" || !ev.IsToMe {
		t.Fatalf("event = %+v", ev)
	}

	// Send via bot.SendMessage and recall by cached target.
	sent, err := bot.SendMessage(core.MessageTarget{Type: "group", GroupID: "999000"}, core.AsMessage("reply"))
	if err != nil {
		t.Fatalf("SendMessage failed: %v", err)
	}
	if sent.MessageID != "777" {
		t.Fatalf("sent = %+v", sent)
	}
	fake.mu.Lock()
	if len(fake.groupSends) != 1 || fake.groupSends[0].id != 999000 {
		t.Fatalf("group sends = %+v", fake.groupSends)
	}
	fake.mu.Unlock()
	if err := bot.RecallMessage("777"); err != nil {
		t.Fatalf("RecallMessage failed: %v", err)
	}
	fake.mu.Lock()
	if len(fake.groupRecalls) != 1 || fake.groupRecalls[0].id != 999000 || fake.groupRecalls[0].seq != 777 {
		t.Fatalf("group recalls = %+v", fake.groupRecalls)
	}
	fake.mu.Unlock()

	// Raw API status and capabilities.
	var status map[string]any
	if err := bot.SendAPI("get_status", nil, &status); err != nil {
		t.Fatalf("get_status failed: %v", err)
	}
	if status["uin"] != int64(12345) || status["online"] != true || status["qr_url"] != "https://qr.example/main" {
		t.Fatalf("status = %+v", status)
	}
	capStatus, err := caps.Invoke(core.CapabilityTarget{Adapter: "gooq", BotID: "12345"}, capBotStatus, nil)
	if err != nil {
		t.Fatalf("bot.status capability failed: %v", err)
	}
	if m, ok := capStatus.(map[string]any); !ok || m["uin"] != int64(12345) {
		t.Fatalf("bot.status = %#v", capStatus)
	}
	if _, err := caps.Invoke(core.CapabilityTarget{Adapter: "gooq", BotID: "12345"}, capGroupGetList, nil); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unsupported capability error = %v", err)
	}
	if err := bot.SendAPI("nonexistent", nil, nil); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unsupported API error = %v", err)
	}

	if err := a.Stop("test stop"); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	select {
	case reason := <-disconnected:
		if reason != "test stop" {
			t.Fatalf("disconnect reason = %q", reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no disconnect notification")
	}
	fake.mu.Lock()
	offlineCalls := fake.offlineCalls
	closeCalls := fake.closeCalls
	fake.mu.Unlock()
	if offlineCalls < 1 || closeCalls < 1 {
		t.Fatalf("cleanup calls offline=%d close=%d", offlineCalls, closeCalls)
	}
	if infos := a.Instances(); infos[0].Online {
		t.Fatalf("instance still online after Stop: %+v", infos[0])
	}
	// Stop must be idempotent and not release resources repeatedly.
	if err := a.Stop("again"); err != nil {
		t.Fatalf("second Stop failed: %v", err)
	}
	fake.mu.Lock()
	if fake.offlineCalls != offlineCalls || fake.closeCalls != closeCalls {
		t.Fatalf("Stop is not idempotent: offline %d->%d close %d->%d", offlineCalls, fake.offlineCalls, closeCalls, fake.closeCalls)
	}
	fake.mu.Unlock()
}

func TestFakeBotOfflineDisconnectsAndStops(t *testing.T) {
	fake := &fakeClient{uin: 12345}
	connected := make(chan *core.Bot, 1)
	disconnected := make(chan string, 1)
	hooks := &core.RuntimeHooks{
		Logger:            testLogger(),
		OnBotConnected:    func(b *core.Bot) { connected <- b },
		OnBotDisconnected: func(b *core.Bot, reason string) { disconnected <- reason },
	}
	actx, _, _ := newTestAdapterContext(hooks)
	a, factory := newFakeAdapter(t, fake)
	if err := a.Start(actx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("bot did not connect")
	}
	factory.getOptions().OnEvent(gooqevent.BotOfflineEvent{Reason: "kicked by server"})
	select {
	case reason := <-disconnected:
		if reason != "kicked by server" {
			t.Fatalf("disconnect reason = %q", reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("offline event did not disconnect bot")
	}
	waitFor(t, 2*time.Second, func() bool {
		fake.mu.Lock()
		offlineCalls := fake.offlineCalls
		fake.mu.Unlock()
		return !a.Instances()[0].Online && offlineCalls >= 1
	})
	_ = a.Stop("cleanup")
}

func TestFakeLoginErrorDoesNotBlockStart(t *testing.T) {
	fake := &fakeClient{uin: 12345, loginErr: errors.New("bad signer")}
	hooks := &core.RuntimeHooks{Logger: testLogger()}
	actx, _, _ := newTestAdapterContext(hooks)
	a, _ := newFakeAdapter(t, fake)
	if err := a.Start(actx); err != nil {
		t.Fatalf("Start should be asynchronous: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.loginCalls > 0
	})
	if err := a.Stop("done"); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
}
