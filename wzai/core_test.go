package wzai_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wzai/wzai/core"
)

func TestAccessControlRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config", "core", "access-control.json")
	policy := &core.AccessControl{
		Version: 1,
		Global: core.AccessScope{
			Plugins:  map[string]core.AccessAction{"chat": core.ActionAllow},
			Commands: map[string]map[string]core.AccessAction{"help": {"status": core.ActionBlock}},
		},
		Groups: map[string]core.AccessScope{
			"9000": {Plugins: map[string]core.AccessAction{"chat": core.ActionBlock}},
		},
		Users: map[string]core.AccessScope{
			"42": {Commands: map[string]map[string]core.AccessAction{"help": {"status": core.ActionAllow}}},
		},
	}
	if err := core.SaveAccessControl(path, policy); err != nil {
		t.Fatal(err)
	}
	loaded, err := core.LoadAccessControl(path)
	if err != nil {
		t.Fatal(err)
	}
	// user scope wins over group/global
	if got := loaded.Resolve("42", "9000", "help", "status"); got != core.ActionAllow {
		t.Fatalf("user rule should win, got %q", got)
	}
	// group rule blocks chat in that group
	if got := loaded.Resolve("43", "9000", "chat", ""); got != core.ActionBlock {
		t.Fatalf("group rule should block, got %q", got)
	}
	// global plugin allow applies elsewhere
	if got := loaded.Resolve("43", "1234", "chat", ""); got != core.ActionAllow {
		t.Fatalf("global rule should allow, got %q", got)
	}
	// missing policy file is nil, not an error
	missing, err := core.LoadAccessControl(filepath.Join(dir, "nope.json"))
	if err != nil || missing != nil {
		t.Fatalf("missing file: %v %v", loaded, err)
	}
	_ = os.Remove(path)
}

func TestConfigDefaults(t *testing.T) {
	c := &core.Config{}
	c.Defaults()
	if c.Prefix != "." || c.PluginsDir != "plugins" || c.ExternalDir != "plugins_ext" || c.LogLevel != "info" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestMessageHelpers(t *testing.T) {
	m := core.AsMessage([]core.Segment{
		core.S.At("123"),
		core.S.Reply("m1"),
		core.S.Text("hello"),
	})
	if !m.HasType("at") || m.QuoteID() != "m1" {
		t.Fatalf("helpers broken: %+v", m)
	}
	if got := m.AtOf(); len(got) != 1 || got[0] != "123" {
		t.Fatalf("AtOf = %v", got)
	}
	if m.Text() != "hello" {
		t.Fatalf("Text = %q", m.Text())
	}
}

func TestSessionKeys(t *testing.T) {
	e := &core.Event{Adapter: "ob", BotID: "1", MessageType: "group", GroupID: "9", UserID: "5"}
	if e.SessionID() != "ob:1:group:9" {
		t.Fatalf("SessionID = %q", e.SessionID())
	}
	if e.UserSessionID() != "ob:1:5@group:9" {
		t.Fatalf("UserSessionID = %q", e.UserSessionID())
	}
	p := &core.Event{Adapter: "ob", BotID: "1", MessageType: "private", UserID: "5"}
	if p.SessionID() != "ob:1:private:5" {
		t.Fatalf("private SessionID = %q", p.SessionID())
	}
}

func TestDedupBypass(t *testing.T) {
	r := core.NewCorrelator()
	e := &core.Event{Kind: core.KindMessage, MessageType: "group", GroupID: "1", UserID: "2",
		Adapter: "a", BotID: "1", Message: core.AsMessage("x")}
	if r.Observe(e) {
		t.Fatal("first observe must not dedupe")
	}
	e2 := e
	e2.Adapter = "b"
	e2.BotID = "2"
	if !r.Observe(e2) {
		t.Fatal("cross-adapter copy must dedupe")
	}
}
