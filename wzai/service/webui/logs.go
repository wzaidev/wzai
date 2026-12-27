package webui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// logLine is one entry in the ring buffer.
type logLine struct {
	TS    int64  `json:"ts"`
	Level string `json:"level"`
	Text  string `json:"text"`
}

// logBuffer is a fixed-size ring of recent log lines with subscription.
type logBuffer struct {
	mu    sync.Mutex
	lines []logLine
	cap   int
	pos   int

	subMu sync.Mutex
	subs  map[chan logLine]struct{}
}

func newLogBuffer(capacity int) *logBuffer {
	if capacity <= 0 {
		capacity = 500
	}
	return &logBuffer{
		lines: make([]logLine, 0, capacity),
		cap:   capacity,
		subs:  map[chan logLine]struct{}{},
	}
}

// Append adds a line to the ring and notifies subscribers.
func (b *logBuffer) Append(level, text string) {
	l := logLine{TS: time.Now().UnixMilli(), Level: level, Text: text}
	b.mu.Lock()
	if len(b.lines) < b.cap {
		b.lines = append(b.lines, l)
	} else {
		b.lines[b.pos] = l
	}
	b.pos = (b.pos + 1) % b.cap
	b.mu.Unlock()
	b.subMu.Lock()
	for ch := range b.subs {
		select {
		case ch <- l:
		default:
		}
	}
	b.subMu.Unlock()
}

// Recent returns up to max recent lines in chronological order.
func (b *logBuffer) Recent(max int) []logLine {
	if max <= 0 {
		max = 50
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(b.lines)
	if n == 0 {
		return nil
	}
	if n <= max {
		out := make([]logLine, n)
		// ring may be partially filled; order from write head outward
		start := 0
		if len(b.lines) == b.cap {
			start = b.pos
		}
		for i := 0; i < n; i++ {
			out[i] = b.lines[(start+i)%len(b.lines)]
		}
		return out
	}
	out := make([]logLine, 0, max)
	for i := 0; i < max; i++ {
		idx := (b.pos - max + i + b.cap) % b.cap
		out = append(out, b.lines[idx])
	}
	return out
}

// Subscribe returns a channel that receives new lines; call cancel to stop.
func (b *logBuffer) Subscribe() (ch chan logLine, cancel func()) {
	ch = make(chan logLine, 256)
	b.subMu.Lock()
	b.subs[ch] = struct{}{}
	b.subMu.Unlock()
	return ch, func() {
		b.subMu.Lock()
		delete(b.subs, ch)
		close(ch)
		b.subMu.Unlock()
	}
}

// streamLogs serves logs over SSE (Server-Sent Events) — simpler and more
// reliable than WebSocket for line streaming.
func (s *Service) streamLogs(w http.ResponseWriter, r *http.Request) {
	if s.logs == nil {
		writeError(w, 500, "log buffer unavailable")
		return
	}
	if s.users != nil {
		if _, ok := s.userFromRequest(r); !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	// backlog
	for _, l := range s.logs.Recent(100) {
		fmt.Fprintf(w, "data: %s\n\n", mustJSON(l))
	}
	flusher.Flush()

	ch, cancel := s.logs.Subscribe()
	defer cancel()

	ctx := r.Context()
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case l, ok := <-ch:
			if !ok {
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", mustJSON(l))
			flusher.Flush()
		case <-keepalive.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func mustJSON(l logLine) string {
	raw, _ := json.Marshal(l)
	return string(raw)
}
