package wzai_test

import (
	"testing"
	"time"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
)

// testAdapter is a minimal adapter that dispatches a fixed event on demand.
type testAdapter struct {
	actx *core.AdapterContext
	bot  *core.Bot
}

func (a *testAdapter) Name() string { return "testadapter" }

func (a *testAdapter) Start(actx *core.AdapterContext) error {
	a.actx = actx
	a.bot = &core.Bot{
		ID:       "bot1",
		Adapter:  "testadapter",
		Nickname: "tester",
		Online:   true,
		SendMessage: func(target core.MessageTarget, m *core.Message) (*core.SentMessage, error) {
			return &core.SentMessage{MessageID: "42"}, nil
		},
		SendAPI: func(action string, params map[string]any, out any) error { return nil },
	}
	actx.RegisterBot(a.bot)
	return nil
}

func (a *testAdapter) Stop(reason string) error { return nil }

func (a *testAdapter) emit(text string) *core.Event {
	ev := &core.Event{
		Kind:        core.KindMessage,
		Type:        "message.group",
		Routes:      core.BuildRoutes("testadapter", "message", "group"),
		Adapter:     "testadapter",
		BotID:       "bot1",
		Bot:         a.bot,
		MessageType: "group",
		GroupID:     "777",
		UserID:      "10001",
		Sender:      core.SenderInfo{UserID: "10001", Nickname: "owner"},
		RawMessage:  text,
		Message:     core.AsMessage(text),
	}
	a.actx.Dispatch(ev)
	return ev
}

// TestRuntimePipelineOrder proves the dispatch order: waiter -> command -> handler.
func TestRuntimePipelineOrder(t *testing.T) {
	dir := t.TempDir()
	core.RegisterAdapter(core.AdapterDefinition{
		Name: "orderadapter", Version: "1", APIVersion: 1,
		Create: func(cc core.AdapterCreateContext) (core.Adapter, error) { return &testAdapter{}, nil },
	})
	var handlerCalls, commandCalls int

	rt, err := wzai.Start(wzai.Options{
		CWD: dir,
		BuiltinPlugins: []wzai.Plugin{
			wzai.DefinePlugin(wzai.Plugin{
				Name: "probe",
				Setup: func(ctx *wzai.Context) (func(), error) {
					ctx.Command(&core.Command{
						Name:    "probe",
						Handler: func(c *core.CommandContext) { commandCalls++ },
					})
					ctx.Handle("message", func(e *core.Event) { handlerCalls++ })
					return nil, nil
				},
			}),
		},
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer rt.Stop("test")

	bot := &core.Bot{ID: "bot1", Adapter: "probe", Online: true,
		SendMessage: func(core.MessageTarget, *core.Message) (*core.SentMessage, error) {
			return &core.SentMessage{MessageID: "1"}, nil
		},
		SendAPI: func(string, map[string]any, any) error { return nil }}
	actx := core.NewAdapterContext("probe", rt.Bus(), rt.Caps(), &core.RuntimeHooks{})
	unreg := actx.RegisterBot(bot)
	defer unreg()

	ev := &core.Event{
		Kind: core.KindMessage, Type: "message.group",
		Routes:  core.BuildRoutes("probe", "message", "group"),
		Adapter: "probe", BotID: "bot1", Bot: bot,
		MessageType: "group", GroupID: "1", UserID: "2",
		RawMessage: ".probe hi", Message: core.AsMessage(".probe hi"),
	}
	actx.Dispatch(ev)

	if commandCalls != 1 {
		t.Fatalf("command called %d times", commandCalls)
	}
	if handlerCalls != 0 {
		t.Fatalf("handler must not see a consumed command, got %d", handlerCalls)
	}

	// Same town, different message: handler runs and command does not.
	ev2 := &core.Event{
		Kind: core.KindMessage, Type: "message.group",
		Routes:  core.BuildRoutes("probe", "message", "group"),
		Adapter: "probe", BotID: "bot1", Bot: bot,
		MessageType: "group", GroupID: "1", UserID: "2",
		RawMessage: "plain text", Message: core.AsMessage("plain text"),
	}
	actx.Dispatch(ev2)
	if handlerCalls != 1 || commandCalls != 1 {
		t.Fatalf("handler=%d command=%d", handlerCalls, commandCalls)
	}
}

// TestRuntimeWaiterPreemptsCommand ensures a pending prompt swallows the next
// message even if it looks like a command.
func TestRuntimeWaiterPreemptsCommand(t *testing.T) {
	core.RegisterAdapter(core.AdapterDefinition{
		Name: "waitadapter", Version: "1", APIVersion: 1,
		Create: func(cc core.AdapterCreateContext) (core.Adapter, error) { return &testAdapter{}, nil },
	})
	rt, err := wzai.Start(wzai.Options{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop("test")

	bot := &core.Bot{ID: "bot9", Adapter: "waitadapter", Online: true,
		SendMessage: func(core.MessageTarget, *core.Message) (*core.SentMessage, error) {
			return &core.SentMessage{MessageID: "1"}, nil
		},
		SendAPI: func(string, map[string]any, any) error { return nil }}
	actx := core.NewAdapterContext("waitadapter", rt.Bus(), rt.Caps(), &core.RuntimeHooks{})
	unreg := actx.RegisterBot(bot)
	defer unreg()

	var commandRan bool
	rt.Commands().Register("test", &core.Command{Name: "answer", Handler: func(*core.CommandContext) { commandRan = true }})

	ev := &core.Event{
		Kind: core.KindMessage, Type: "message.private",
		Routes:  core.BuildRoutes("waitadapter", "message", "private"),
		Adapter: "waitadapter", BotID: "bot9", Bot: bot,
		MessageType: "private", UserID: "314",
		Message: core.AsMessage("start"),
	}
	got := make(chan *core.Event, 1)
	go func() { got <- rt.Waiters().WaitFor(ev.UserSessionID(), core.WaitOptions{Timeout: time.Second}) }()
	time.Sleep(30 * time.Millisecond)

	reply := &core.Event{
		Kind: core.KindMessage, Type: "message.private",
		Routes:  core.BuildRoutes("waitadapter", "message", "private"),
		Adapter: "waitadapter", BotID: "bot9", Bot: bot,
		MessageType: "private", UserID: "314",
		Message: core.AsMessage(".answer"),
	}
	actx.Dispatch(reply)

	select {
	case e := <-got:
		if e == nil || e.Message.Text() != ".answer" {
			t.Fatalf("waiter got %+v", e)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not receive the reply")
	}
	if commandRan {
		t.Fatal("waiter must consume the event before command dispatch")
	}
}

func TestRuntimeOwnersFromConfig(t *testing.T) {
	dir := t.TempDir()
	rt, err := wzai.Start(wzai.Options{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop("test")
	if err := rt.UpdateConfig(func(c *core.Config) { c.Owners = []any{"555"}; c.Admins = []any{"666"} }); err != nil {
		t.Fatal(err)
	}
	rt.Permission().SetOwners(rt.Config().Owners)
	rt.Permission().SetAdmins(rt.Config().Admins)
	if !rt.Permission().IsMaster("555") || !rt.Permission().IsConfiguredAdmin("666") {
		t.Fatal("permission lists not refreshed")
	}
}
