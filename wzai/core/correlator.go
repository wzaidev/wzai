package core

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Correlator deduplicates the same logical event arriving from several
// adapters/accounts (for example NapCat and Lagrange both relaying one QQ
// message). It mirrors mioku's EventCorrelator: messages are fingerprinted by
// sender/content and deduped for messageTTL, while notices/requests use a
// shorter key set and a longer TTL.
type Correlator struct {
	mu       sync.Mutex
	groups   map[string]*correlationGroup
	order    []string
	inserts  int
	maxSize  int
	msgTTL   time.Duration
	otherTTL time.Duration

	stats CorrelatorStats
}

// CorrelatorStats is a snapshot of dedup counters (for the webui).
type CorrelatorStats struct {
	Observed  int `json:"observed"`
	Duplicate int `json:"duplicate"`
	Evicted   int `json:"evicted"`
	Groups    int `json:"groups"`
}

type correlationGroup struct {
	primary      *Event
	first        time.Time
	last         time.Time
	adapters     map[string]struct{}
	bots         map[string]struct{}
	participants map[string]struct{}
	dupCount     int
}

// NewCorrelator creates a correlator with mioku's default windows.
func NewCorrelator() *Correlator {
	return &Correlator{
		groups:   map[string]*correlationGroup{},
		maxSize:  4096,
		msgTTL:   15 * time.Second,
		otherTTL: 60 * time.Second,
	}
}

// SetWindows overrides the TTLs (mainly for tests).
func (c *Correlator) SetWindows(msg, other time.Duration) {
	c.mu.Lock()
	c.msgTTL, c.otherTTL = msg, other
	c.mu.Unlock()
}

// Observe records the event and reports whether it is a duplicate. The first
// sighting becomes the primary event. Crucially, a repeat from the *same*
// adapter+account is NOT a duplicate (the user may genuinely send the same text
// twice); only a copy arriving from a different adapter/account is dropped.
func (c *Correlator) Observe(ev *Event) (duplicate bool) {
	if c == nil || ev == nil {
		return false
	}
	key := correlationKey(ev)
	if key == "" {
		return false
	}
	now := time.Now()
	participant := ev.Adapter + ":" + ev.BotID
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stats.Observed++

	c.pruneLocked(now)

	if g, ok := c.groups[key]; ok {
		if _, seen := g.participants[participant]; seen {
			// Same account repeating the same content: not a duplicate.
			g.last = now
			return false
		}
		g.last = now
		g.dupCount++
		g.participants[participant] = struct{}{}
		if ev.Adapter != "" {
			g.adapters[ev.Adapter] = struct{}{}
		}
		if ev.BotID != "" {
			g.bots[ev.BotID] = struct{}{}
		}
		c.stats.Duplicate++
		return true
	}

	g := &correlationGroup{
		primary:      ev,
		first:        now,
		last:         now,
		adapters:     map[string]struct{}{},
		bots:         map[string]struct{}{},
		participants: map[string]struct{}{participant: {}},
	}
	if ev.Adapter != "" {
		g.adapters[ev.Adapter] = struct{}{}
	}
	if ev.BotID != "" {
		g.bots[ev.BotID] = struct{}{}
	}
	c.groups[key] = g
	c.order = append(c.order, key)

	if len(c.groups) > c.maxSize {
		c.evictOldestLocked()
	}
	return false
}

// Participants returns the adapters and bots that saw the same event.
func (c *Correlator) Participants(ev *Event) (adapters, bots []string) {
	if c == nil {
		return nil, nil
	}
	key := correlationKey(ev)
	if key == "" {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	g, ok := c.groups[key]
	if !ok {
		return nil, nil
	}
	for a := range g.adapters {
		adapters = append(adapters, a)
	}
	for b := range g.bots {
		bots = append(bots, b)
	}
	return adapters, bots
}

// Stats returns a counters snapshot.
func (c *Correlator) Stats() CorrelatorStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Groups = len(c.groups)
	return s
}

// Clear drops all correlation state.
func (c *Correlator) Clear() {
	c.mu.Lock()
	c.groups = map[string]*correlationGroup{}
	c.order = nil
	c.mu.Unlock()
}

func (c *Correlator) pruneLocked(now time.Time) {
	if c.inserts++; c.inserts%128 != 0 {
		return
	}
	stale := make([]string, 0, 16)
	for key, g := range c.groups {
		ttl := c.msgTTL
		if g.primary.Kind != KindMessage {
			ttl = c.otherTTL
		}
		if now.Sub(g.last) > ttl {
			stale = append(stale, key)
		}
	}
	for _, k := range stale {
		delete(c.groups, k)
	}
	if len(stale) > 0 {
		c.compactOrderLocked()
	}
}

func (c *Correlator) evictOldestLocked() {
	for len(c.groups) > c.maxSize && len(c.order) > 0 {
		k := c.order[0]
		c.order = c.order[1:]
		if _, ok := c.groups[k]; ok {
			delete(c.groups, k)
			c.stats.Evicted++
		}
	}
}

func (c *Correlator) compactOrderLocked() {
	out := c.order[:0]
	for _, k := range c.order {
		if _, ok := c.groups[k]; ok {
			out = append(out, k)
		}
	}
	c.order = out
}

// correlationKey builds the dedup fingerprint for an event.
func correlationKey(ev *Event) string {
	if ev == nil {
		return ""
	}
	switch ev.Kind {
	case KindMessage:
		uid := ev.UserID
		if uid == "" {
			uid = ev.Sender.UserID
		}
		if uid == "" {
			return ""
		}
		scope := ev.GroupID
		if scope == "" {
			scope = "private"
		}
		return "m|" + ev.MessageType + "|" + scope + "|" + uid + "|" + contentSignature(ev.Message)
	case KindNotice:
		if ev.GroupID == "" && ev.UserID == "" {
			return ""
		}
		return fmt.Sprintf("n|%s|%s|%s|%s|%s|%d", ev.Type, ev.GroupID, ev.UserID, ev.OperatorID, ev.SubType, ev.Time/1)
	case KindRequest:
		return fmt.Sprintf("r|%s|%s|%s|%d", ev.Type, ev.GroupID, ev.UserID, ev.Time)
	}
	return ""
}

// contentSignature hashes message content, ignoring reply segments (different
// accounts see different message ids for the same quoted message).
func contentSignature(m *Message) string {
	if m == nil {
		return ""
	}
	var b strings.Builder
	for _, s := range m.Segments {
		switch s.Type {
		case "reply":
			continue
		case "text":
			t := s.Data["text"]
			if len(t) > 256 {
				t = t[:256]
			}
			b.WriteString("t:")
			b.WriteString(t)
		case "at":
			b.WriteString("a:")
			b.WriteString(s.Data["qq"])
		case "image":
			b.WriteString("i:")
			b.WriteString(imageSignature(s))
		default:
			b.WriteString(s.Type)
		}
		b.WriteString("\x1f")
	}
	sum := sha1.Sum([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

func imageSignature(s Segment) string {
	if s.Attach != nil {
		if s.Attach.ID != "" {
			return s.Attach.ID
		}
		if s.Attach.URL != "" {
			return normalizeURL(s.Attach.URL)
		}
	}
	if u := s.Data["url"]; u != "" {
		return normalizeURL(u)
	}
	if f := s.Data["file"]; f != "" {
		if i := strings.Index(f, "?"); i > 0 {
			f = f[:i]
		}
		return f
	}
	return ""
}

// normalizeURL strips volatile query parameters (token, rkey, ...) that differ
// between accounts for the same uploaded image.
func normalizeURL(u string) string {
	if i := strings.Index(u, "?"); i > 0 {
		return u[:i]
	}
	return u
}
