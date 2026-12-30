package core

import (
	"encoding/json"
	"sync/atomic"
	"testing"
)

func TestEventStopStopsLaterPriorityGroups(t *testing.T) {
	bus := NewEventBus(nil)
	var lowCalled, highCalled, sameGroupCalled atomic.Int32
	bus.Register("message", func(ev *Event) {
		lowCalled.Add(1)
		ev.Stop()
	}, "low", 10)
	// Same priority + same route: runs concurrently with the stopper and is
	// not cancelled mid-group.
	bus.Register("message", func(ev *Event) {
		sameGroupCalled.Add(1)
	}, "same", 10)
	bus.Register("message", func(ev *Event) {
		highCalled.Add(1)
	}, "high", 100)

	ev := &Event{Kind: KindMessage, Type: "message", Routes: []string{"message"}}
	bus.DispatchDirect(ev)
	if !ev.Stopped {
		t.Fatal("expected event to be marked stopped")
	}
	if lowCalled.Load() != 1 || sameGroupCalled.Load() != 1 {
		t.Fatalf("current group must still complete, low=%d same=%d", lowCalled.Load(), sameGroupCalled.Load())
	}
	if highCalled.Load() != 0 {
		t.Fatal("higher priority group must not run after Stop")
	}
}

func TestEventStopStopsLaterRouteSpecificityGroups(t *testing.T) {
	bus := NewEventBus(nil)
	var highCalled atomic.Int32
	bus.Register("message.group", func(ev *Event) {
		ev.Stop()
	}, "specific", 10)
	bus.Register("message.*", func(ev *Event) {
		highCalled.Add(1)
	}, "wildcard", 10)

	ev := &Event{Type: "message.group", Routes: []string{"message.group", "message"}}
	bus.DispatchDirect(ev)
	if !ev.Stopped {
		t.Fatal("expected event stopped")
	}
	if highCalled.Load() != 0 {
		t.Fatal("less specific route group must not run after Stop")
	}
}

func TestEventStoppedFieldIsNotSerialized(t *testing.T) {
	ev := &Event{Kind: KindMessage, Type: "message", Routes: []string{"message"}}
	ev.Stop()
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["Stopped"]; ok {
		t.Fatalf("Stopped must not be serialized: %s", raw)
	}
	if _, ok := m["stopped"]; ok {
		t.Fatalf("stopped must not be serialized: %s", raw)
	}
}

func TestEventWithoutStopRunsAllGroups(t *testing.T) {
	bus := NewEventBus(nil)
	var highCalled atomic.Int32
	bus.Register("message", func(ev *Event) {}, "low", 10)
	bus.Register("message", func(ev *Event) { highCalled.Add(1) }, "high", 100)
	ev := &Event{Type: "message", Routes: []string{"message"}}
	bus.DispatchDirect(ev)
	if ev.Stopped {
		t.Fatal("event must not be stopped")
	}
	if highCalled.Load() != 1 {
		t.Fatal("high priority handler should run normally")
	}
}

func TestEventStopNilSafe(t *testing.T) {
	var ev *Event
	ev.Stop()
}
