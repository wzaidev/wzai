package wzai_test

import (
	"testing"
	"time"

	"github.com/wzai/wzai/core"
)

func newTestManager() (*core.CommandManager, *core.Permission) {
	perm := core.NewPermission()
	perm.SetOwners([]any{"10001"})
	perm.SetAdmins([]any{"10002"})
	return core.NewCommandManager(perm, func() string { return "." }, nil), perm
}

func msgEvent(text, userID string) *core.Event {
	return &core.Event{
		Kind:        core.KindMessage,
		Type:        "message.group",
		Routes:      core.BuildRoutes("test", "message", "group"),
		Adapter:     "test",
		BotID:       "1",
		MessageType: "group",
		GroupID:     "9000",
		UserID:      userID,
		Sender:      core.SenderInfo{UserID: userID, Nickname: "u" + userID},
		Message:     core.AsMessage(text),
	}
}

func TestCommandDispatchConsumesAndParsesArgs(t *testing.T) {
	m, _ := newTestManager()
	var got []string
	m.Register("demo", &core.Command{
		Name:    "echo",
		Aliases: []string{"复读"},
		Handler: func(c *core.CommandContext) { got = append(got, c.Args...) },
	})

	if !m.Dispatch(msgEvent(".echo a b", "1")) {
		t.Fatal("expected dispatch to return true")
	}
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("unexpected args: %v", got)
	}

	// alias works
	if !m.Dispatch(msgEvent(".复读 x", "1")) || got[len(got)-1] != "x" {
		t.Fatalf("alias not matched: %v", got)
	}

	// no prefix -> no dispatch
	if m.Dispatch(msgEvent("echo a", "1")) {
		t.Fatal("command without prefix must not match")
	}

	// word boundary: ".echoes" must not match "echo"
	if m.Dispatch(msgEvent(".echoes a", "1")) {
		t.Fatal("prefix-word boundary violated")
	}
}

func TestCommandPermissionSilentlyConsumes(t *testing.T) {
	m, _ := newTestManager()
	called := false
	m.Register("demo", &core.Command{
		Name:       "ban",
		Permission: core.RoleAdmin,
		Handler:    func(c *core.CommandContext) { called = true },
	})

	if !m.Dispatch(msgEvent(".ban", "5555")) {
		t.Fatal("permission-denied command should still consume the event")
	}
	if called {
		t.Fatal("member must not execute admin command")
	}
	if !m.Dispatch(msgEvent(".ban", "10001")) || !called {
		t.Fatal("owner should execute admin command")
	}
}

func TestCommandRegexMatch(t *testing.T) {
	m, _ := newTestManager()
	var args []string
	m.Register("demo", &core.Command{
		Name:  "重新",
		Match: mustRe(`^重来\s+(.+)$`),
		Handler: func(c *core.CommandContext) {
			args = c.Match[1:]
		},
	})
	// A regex command with its own name still matches by name.
	if !m.Dispatch(msgEvent(".重来 第一题", "1")) {
		t.Fatal("regex command did not match")
	}
	if len(args) != 1 || args[0] != "第一题" {
		t.Fatalf("unexpected capture: %v", args)
	}
}

func TestCommandPriorityOrder(t *testing.T) {
	m, _ := newTestManager()
	var order []string
	m.Register("a", &core.Command{Name: "x", Priority: 200, Handler: func(*core.CommandContext) { order = append(order, "a") }})
	m.Register("b", &core.Command{Name: "x", Priority: 10, Handler: func(*core.CommandContext) { order = append(order, "b") }})
	m.Dispatch(msgEvent(".x", "1"))
	if len(order) != 1 || order[0] != "b" {
		t.Fatalf("expected only the highest-priority command to run, got %v", order)
	}
}

func TestRoleLadder(t *testing.T) {
	perm := core.NewPermission()
	perm.SetOwners([]any{"1"})
	perm.SetAdmins([]any{"2"})

	groupOwner := msgEvent("hi", "3")
	groupOwner.Sender.Role = "owner"
	if perm.RoleOf(groupOwner) != core.RoleOwner {
		t.Fatalf("group owner role = %v", perm.RoleOf(groupOwner))
	}
	groupAdmin := msgEvent("hi", "4")
	groupAdmin.Sender.Role = "admin"
	if perm.RoleOf(groupAdmin) != core.RoleAdmin {
		t.Fatalf("group admin role = %v", perm.RoleOf(groupAdmin))
	}
	if perm.RoleOf(msgEvent("hi", "1")) != core.RoleMaster {
		t.Fatal("configured owner must be master")
	}
	if perm.RoleOf(msgEvent("hi", "9")) != core.RoleMember {
		t.Fatal("plain user must be member")
	}
	if !core.RoleOwner.Allows(core.RoleAdmin) || core.RoleAdmin.Allows(core.RoleOwner) {
		t.Fatal("role ladder ordering broken")
	}
}

func TestAccessControlBlocks(t *testing.T) {
	perm := core.NewPermission()
	perm.SetAccess(&core.AccessControl{
		Version: 1,
		Groups: map[string]core.AccessScope{
			"9000": {Plugins: map[string]core.AccessAction{"chat": core.ActionBlock}},
		},
	})
	e := msgEvent("hi", "9")
	if perm.Allowed(e, "chat", "") {
		t.Fatal("group rule should block the plugin")
	}
	if !perm.Allowed(e, "help", "") {
		t.Fatal("unrelated plugin must stay allowed")
	}
	// privileged user bypasses the rule
	owner := msgEvent("hi", "10001")
	perm.SetOwners([]any{"10001"})
	if !perm.Allowed(owner, "chat", "") {
		t.Fatal("owner must bypass access-control")
	}
}

func TestCorrelatorDedupesAcrossAdapters(t *testing.T) {
	c := core.NewCorrelator()
	mk := func(adapter, id string) *core.Event {
		e := msgEvent("同一句话", "42")
		e.Adapter = adapter
		e.MessageID = id
		return e
	}
	first := mk("napcat", "1")
	if c.Observe(first) {
		t.Fatal("first sighting is not a duplicate")
	}
	if !c.Observe(mk("lagrange", "2")) {
		t.Fatal("same content from another adapter must be deduped")
	}
	// different content is not a duplicate
	other := msgEvent("别的话", "42")
	other.Adapter = "lagrange"
	other.MessageID = "3"
	if c.Observe(other) {
		t.Fatal("different content must not dedupe")
	}
	adapters, _ := c.Participants(first)
	if len(adapters) != 2 {
		t.Fatalf("expected 2 participants, got %v", adapters)
	}
}

func TestCorrelatorTTL(t *testing.T) {
	c := core.NewCorrelator()
	c.SetWindows(20*time.Millisecond, 20*time.Millisecond)
	e := msgEvent("x", "1")
	if c.Observe(e) {
		t.Fatal("first must be primary")
	}
	// Force a prune cycle past the TTL.
	time.Sleep(30 * time.Millisecond)
	for i := 0; i < 128; i++ {
		ev := msgEvent("filler", string(rune('a'+i%26)))
		ev.GroupID = "g" + string(rune('a'+i%26))
		c.Observe(ev)
	}
	if c.Observe(msgEvent("x", "1")) {
		t.Fatal("expired entry must be evicted and seen as new")
	}
}

func TestWaitManagerDeliversAndTimesOut(t *testing.T) {
	w := core.NewWaitManager()
	go func() {
		time.Sleep(20 * time.Millisecond)
		w.Deliver(msgEvent("答案是 42", "7"))
	}()
	e := msgEvent("ask", "7")
	got := w.WaitFor(e.UserSessionID(), core.WaitOptions{Timeout: time.Second})
	if got == nil || got.Message.Text() != "答案是 42" {
		t.Fatalf("expected delivered event, got %+v", got)
	}

	start := time.Now()
	got = w.WaitFor(e.UserSessionID(), core.WaitOptions{Timeout: 30 * time.Millisecond})
	if got != nil || time.Since(start) > time.Second {
		t.Fatal("expected timeout with nil event")
	}
}

func TestWaitManagerFilterContinuesPipeline(t *testing.T) {
	w := core.NewWaitManager()
	ch := make(chan *core.Event, 1)
	go func() {
		ch <- w.WaitFor("k", core.WaitOptions{
			Timeout: 50 * time.Millisecond,
			Filter:  func(e *core.Event) bool { return e.Message.Text() == "yes" },
		})
	}()
	time.Sleep(10 * time.Millisecond)
	e := msgEvent("no", "1")
	e.GroupID = ""
	// key mismatch means it is not the waiter's conversation; deliver returns false
	if w.Deliver(e) {
		t.Fatal("unrelated conversation must not consume")
	}
	<-ch
}

func TestBuildRoutesIncludesIntermediateLevels(t *testing.T) {
	routes := core.BuildRoutes("onebotv11", "notice", "group", "poke")
	want := []string{
		"onebotv11:notice.group.poke", "onebotv11:notice.group", "onebotv11:notice", "onebotv11",
		"notice.group.poke", "notice.group", "notice",
	}
	if len(routes) != len(want) {
		t.Fatalf("got %v", routes)
	}
	for i := range want {
		if routes[i] != want[i] {
			t.Fatalf("route[%d] = %q, want %q (all=%v)", i, routes[i], want[i], routes)
		}
	}
	// empty subtype must not leave a dangling dot
	for _, r := range core.BuildRoutes("onebotv11", "message", "group", "") {
		if len(r) > 0 && r[len(r)-1] == '.' {
			t.Fatalf("dangling route %q", r)
		}
	}
}

func TestMiddlewareChainShortCircuit(t *testing.T) {
	bus := core.NewEventBus(nil)
	var calls []string
	bus.Use(func(e *core.Event, next core.Next) {
		calls = append(calls, "mw")
		if e.RawMessage == "silent" {
			return // consume
		}
		next()
	}, "test", false)
	bus.Register("message", func(e *core.Event) { calls = append(calls, "handler") }, "t", 100)

	bus.Dispatch(&core.Event{Kind: core.KindMessage, Type: "message", RawMessage: "hello", Routes: []string{"message"}})
	if len(calls) != 2 || calls[1] != "handler" {
		t.Fatalf("middleware should pass through: %v", calls)
	}

	calls = nil
	bus.Dispatch(&core.Event{Kind: core.KindMessage, Type: "message", RawMessage: "silent", Routes: []string{"message"}})
	if len(calls) != 1 {
		t.Fatalf("middleware should consume event: %v", calls)
	}
}

func TestWildcardRouteMatchesSelf(t *testing.T) {
	bus := core.NewEventBus(nil)
	hits := 0
	bus.Register("message.*", func(*core.Event) { hits++ }, "t", 100)
	bus.DispatchDirect(&core.Event{Type: "message", Routes: []string{"message"}})
	if hits != 1 {
		t.Fatalf("message.* should match message, hits=%d", hits)
	}
}
