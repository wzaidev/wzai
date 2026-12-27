package webui

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRoutePatternsUnique guards against a ServeMux panic: registering the same
// pattern twice is a runtime panic, not a compile error, so it needs a test.
func TestRoutePatternsUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range New(nil, nil).Routes() {
		if seen[r.Pattern] {
			t.Errorf("duplicate route pattern %q", r.Pattern)
		}
		seen[r.Pattern] = true
		if r.Handler == nil {
			t.Errorf("%s has no handler", r.Pattern)
		}
		if r.Summary == "" {
			t.Errorf("%s has no summary", r.Pattern)
		}
	}
}

// TestRoutePatternsWellFormed keeps the table usable by both ServeMux and the
// docs renderer: every pattern is "METHOD /path" or "/path".
func TestRoutePatternsWellFormed(t *testing.T) {
	for _, r := range New(nil, nil).Routes() {
		if m := r.Method(); m != "" && m != strings.ToUpper(m) {
			t.Errorf("%s: method %q must be upper-case", r.Pattern, m)
		}
		if p := r.Path(); !strings.HasPrefix(p, "/") {
			t.Errorf("%s: path must start with /", r.Pattern)
		}
	}
}

// TestHandlerRegistersEveryRoute catches the bug class where a route exists in
// the table but was never wired into the mux (silent 404s in production).
func TestHandlerRegistersEveryRoute(t *testing.T) {
	svc := New(nil, nil)
	h := svc.Handler()
	for _, r := range svc.Routes() {
		if r.Stream {
			continue
		}
		m := r.Method()
		if m == "" {
			m = "GET"
		}
		req := httptest.NewRequest(m, fillWildcards(r.Path()), nil)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(rec, req)
		}()
		<-done
		// 404 from the mux means the pattern was never registered; 404 from a
		// handler ("no such endpoint") also funnels here, so compare bodies.
		if rec.Code == 404 && strings.Contains(rec.Body.String(), "no such endpoint") {
			t.Errorf("route %s answers 404: it was not (or wrongly) registered", r.Pattern)
		}
	}
}
