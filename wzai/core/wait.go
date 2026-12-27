package core

import (
	"sync"
	"time"
)

// WaitManager implements "wait for the user's next message" (karin ctx() and
// koishi session.prompt). A waiter is keyed by conversation and served before
// any middleware/command/handler runs, so interactive flows never leak into
// ordinary chat plugins.
type WaitManager struct {
	mu      sync.Mutex
	waiters map[string]*waiter
}

type waiter struct {
	ch    chan *Event
	match func(*Event) bool
	done  chan struct{}
	once  sync.Once
}

func (w *waiter) finish() {
	w.once.Do(func() { close(w.done) })
}

// NewWaitManager creates an empty waiter registry.
func NewWaitManager() *WaitManager { return &WaitManager{waiters: map[string]*waiter{}} }

// WaitOptions tunes WaitFor.
type WaitOptions struct {
	// Timeout 为 0 时使用默认的 120s；负数表示不设置超时。
	Timeout time.Duration
	// Filter optionally rejects messages. A rejected message continues down
	// the normal pipeline instead of being consumed by the waiter.
	Filter func(*Event) bool
}

// WaitFor blocks until the next event for key arrives, or the timeout fires.
// It returns nil on timeout/cancel.
func (w *WaitManager) WaitFor(key string, opts WaitOptions) *Event {
	if key == "" {
		return nil
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	wt := &waiter{ch: make(chan *Event, 1), match: opts.Filter, done: make(chan struct{})}

	w.mu.Lock()
	if prev, ok := w.waiters[key]; ok {
		prev.finish() // a newer prompt on the same conversation supersedes it
	}
	w.waiters[key] = wt
	w.mu.Unlock()

	var timeoutCh <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	select {
	case ev := <-wt.ch:
		w.remove(key, wt)
		return ev
	case <-wt.done:
		w.remove(key, wt)
		return nil
	case <-timeoutCh:
		w.remove(key, wt)
		return nil
	}
}

func (w *WaitManager) active(key string, wt *waiter) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.waiters[key] == wt
}

func (w *WaitManager) remove(key string, wt *waiter) {
	w.mu.Lock()
	if w.waiters[key] == wt {
		delete(w.waiters, key)
	}
	w.mu.Unlock()
}

// Deliver routes an event to a pending waiter. It returns true when the event
// was consumed by the waiter.
func (w *WaitManager) Deliver(ev *Event) bool {
	if ev == nil {
		return false
	}
	key := ev.UserSessionID()
	w.mu.Lock()
	wt, ok := w.waiters[key]
	if !ok {
		// Fall back to the conversation-level key so group prompts also work.
		if k := ev.SessionID(); k != key {
			if alt, ok2 := w.waiters[k]; ok2 {
				wt, ok, key = alt, true, k
			}
		}
	}
	if !ok {
		w.mu.Unlock()
		return false
	}
	if wt.match != nil && !wt.match(ev) {
		w.mu.Unlock()
		return false
	}
	delete(w.waiters, key)
	w.mu.Unlock()

	select {
	case wt.ch <- ev:
	default:
	}
	return true
}

// Cancel drops a pending waiter for key.
func (w *WaitManager) Cancel(key string) {
	w.mu.Lock()
	wt, ok := w.waiters[key]
	if ok {
		delete(w.waiters, key)
	}
	w.mu.Unlock()
	if ok {
		wt.finish()
	}
}

// CancelAll drops every pending waiter (shutdown path).
func (w *WaitManager) CancelAll() {
	w.mu.Lock()
	ws := w.waiters
	w.waiters = map[string]*waiter{}
	w.mu.Unlock()
	for _, wt := range ws {
		wt.finish()
	}
}

// Count returns the number of pending waiters.
func (w *WaitManager) Count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.waiters)
}
