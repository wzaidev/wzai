package wzai_test

import (
	"testing"

	"github.com/wzai/wzai/core"
)

func TestBuildRoutes(t *testing.T) {
	r := core.BuildRoutes("onebotv11", "message", "group")
	want := map[string]bool{
		"onebotv11:message.group": true,
		"onebotv11:message":       true,
		"onebotv11":               true,
		"message.group":           true,
		"message":                 true,
	}
	for _, x := range r {
		if !want[x] {
			t.Errorf("unexpected route %q", x)
		}
		delete(want, x)
	}
	if len(want) > 0 {
		t.Errorf("missing routes: %v", want)
	}
}

func TestCreateCmd(t *testing.T) {
	c := core.CreateCmd(".help --verbose extra", ".")
	if !c.Matched || c.Cmd != "help" {
		t.Fatalf("got %+v", c)
	}
	if c.Options["verbose"] != "extra" {
		t.Errorf("expected verbose=extra, got %v", c.Options)
	}
}

func TestSegmentBuilder(t *testing.T) {
	m := core.S.Text("hello")
	if m.Type != "text" || m.Data["text"] != "hello" {
		t.Fatalf("got %+v", m)
	}
}

func TestEventBus(t *testing.T) {
	bus := core.NewEventBus(nil)
	var got []string
	bus.Register("message", func(e *core.Event) { got = append(got, "a") }, "test", 100)
	bus.Dispatch(&core.Event{Kind: core.KindMessage, Type: "message", Routes: []string{"message"}})
	if len(got) != 1 {
		t.Fatalf("expected 1 handler call, got %d", len(got))
	}
}

func TestStore(t *testing.T) {
	dir := t.TempDir()
	s, err := core.NewStore(dir+"/test.json", map[string]any{"count": 0})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set("count", 42); err != nil {
		t.Fatal(err)
	}
	if got := s.Get("count"); got != 42 {
		t.Fatalf("expected 42, got %v", got)
	}
}
