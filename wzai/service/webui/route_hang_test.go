package webui

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fillWildcards replaces "{name}"-style segments so a route pattern becomes a
// concrete URL for httptest.
func fillWildcards(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if len(s) > 1 && strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
			name := s[1 : len(s)-1]
			switch name {
			case "key":
				segs[i] = "demo-key"
			case "token":
				segs[i] = "demo-token"
			case "id":
				segs[i] = "demo-id"
			default:
				segs[i] = "demo"
			}
		}
	}
	return strings.Join(segs, "/")
}

// TestRoutePerRouteNoHang walks every registered route with a matching request
// and fails fast on the first one that does not answer within a second. It
// exists because an earlier bug made /api/logs/stream block forever in tests.
func TestRoutePerRouteNoHang(t *testing.T) {
	tmp := t.TempDir()
	svc := New(nil, nil)
	if _, err := svc.EnableAuth(tmp); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.users.UpsertGroup("op", []string{"*"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.users.CreateUser("op", "pw", "op"); err != nil {
		t.Fatal(err)
	}
	sess, err := svc.users.LoginUser("op", "pw")
	if err != nil {
		t.Fatal(err)
	}
	h := svc.Handler()

	// A stub session passes auth (AuthMiddleware is bypassed when users are
	// registered but the token is checked by userFromRequest).
	auth := "Bearer " + sess.Token

	for _, r := range svc.Routes() {
		if r.Stream {
			continue // SSE is covered separately
		}
		m := r.Method()
		if m == "" {
			m = "GET"
		}
		path := fillWildcards(r.Path())
		req := httptest.NewRequest(m, path, nil)
		req.Header.Set("Authorization", auth)

		done := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			done <- rec.Code
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("route %s hung", r.Pattern)
		}
	}
}
