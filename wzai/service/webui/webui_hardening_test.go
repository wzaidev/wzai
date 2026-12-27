package webui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRoutesGrantedByGroupMatchGuards(t *testing.T) {
	tmp := t.TempDir()
	svc := New(nil, nil)
	if _, err := svc.EnableAuth(tmp); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.users.UpsertGroup("auditor", []string{PermOverview, PermLogs}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.users.CreateUser("aud", "pw", "auditor"); err != nil {
		t.Fatal(err)
	}
	sess, err := svc.users.LoginUser("aud", "pw")
	if err != nil {
		t.Fatal(err)
	}
	auth := "Bearer " + sess.Token

	// every permission-gated route must be enforced by its own guard
	for _, r := range svc.Routes() {
		if r.Stream || r.Perm == PermPublic || r.Perm == "" {
			continue
		}
		h := svc.Handler()
		method := r.Method()
		if method == "" {
			method = "GET"
		}
		req := httptest.NewRequest(method, fillWildcards(r.Path()), nil)
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(rec, req)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("route %s hung", r.Pattern)
		}
		if r.Perm == PermOverview || r.Perm == PermLogs {
			if rec.Code == 403 {
				t.Errorf("%s should be granted to auditor, got 403", r.Pattern)
			}
		} else if rec.Code != 403 {
			t.Errorf("%s should be denied to auditor, got %d", r.Pattern, rec.Code)
		}
	}
}

func TestErrorEnvelopeIsUniform(t *testing.T) {
	svc := New(nil, nil)
	h := svc.Handler()

	// unknown route under /api must not leak a stack trace or plain text
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/definitely-missing", nil))
	if rec.Code >= 500 {
		t.Fatalf("unknown path should be 404, got %d", rec.Code)
	}

	// bad JSON on a public write endpoint yields the same envelope shape
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader([]byte("{"))))
	if ct := rec.Header().Get("Content-Type"); ct == "" {
		t.Fatal("missing content type on error")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body is not JSON: %v", err)
	}
	if body["code"] == nil {
		t.Fatal("error envelope missing code")
	}
}

func TestPermissionCatalogueComplete(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range New(nil, nil).Routes() {
		if r.Perm == "" || r.Perm == PermPublic {
			continue
		}
		seen[r.Perm] = true
	}
	for _, p := range AllPerms {
		if !seen[p] {
			t.Errorf("permission %q has no route using it", p)
		}
		if PermLabels[p] == "" {
			t.Errorf("permission %q has no label", p)
		}
	}
	for p := range seen {
		found := false
		for _, known := range AllPerms {
			if known == p {
				found = true
			}
		}
		if !found {
			t.Errorf("route uses unknown permission %q", p)
		}
	}
}

func TestMenuTreeRespectsPermissions(t *testing.T) {
	viewer := map[string]bool{PermOverview: true, PermLogs: true}
	nodes := buildMenuTree(viewer, nil)
	if len(nodes) < 2 {
		t.Fatalf("expected overview + at least one group, got %d", len(nodes))
	}
	// overview is a top-level page now
	if nodes[0].Path != "/overview" {
		t.Fatalf("first node = %q", nodes[0].Path)
	}
	// a viewer must never receive the users page
	for _, n := range nodes {
		for _, c := range n.Children {
			if c.Path == "users" {
				t.Fatal("viewer must not see 用户与用户组")
			}
		}
	}
	// homePath must point at something the caller can open
	if got := homePathFor(viewer); got != "/overview" {
		t.Fatalf("homePath = %q", got)
	}
	if got := homePathFor(map[string]bool{PermLogs: true}); got != "/sys-diagnose/logs" {
		t.Fatalf("logs-only homePath = %q", got)
	}
	if got := homePathFor(map[string]bool{}); got != "/dashboard" {
		t.Fatalf("empty homePath = %q", got)
	}
	// every node must carry a component path: backend access mode makes this
	// tree the only route source, and a missing/wrong component renders 404.
	for _, n := range buildMenuTree(map[string]bool{"*": true}, nil) {
		if n.Component == "" && len(n.Children) == 0 {
			t.Errorf("node %s has neither component nor children", n.Path)
		}
		for _, c := range n.Children {
			if c.Component == "" {
				t.Errorf("child %s/%s has no component", n.Path, c.Path)
			}
		}
	}
}

// TestCSRFAcceptsEchoedCookieValue pins the exact contract a browser follows:
// read document.cookie, send the same string in X-CSRF-Token. No client-side
// crypto is available, so any scheme requiring a derived value is broken.
func TestCSRFAcceptsEchoedCookieValue(t *testing.T) {
	key := []byte("ignored")
	h := WithCSRF(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), key)

	const cookieVal = "9f8e7d6c5b4a39281706f5e4d3c2b1a0"
	req := httptest.NewRequest("POST", "/api/anything", nil)
	req.AddCookie(&http.Cookie{Name: "wz_csrf", Value: cookieVal})
	req.Header.Set("X-CSRF-Token", cookieVal)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("echoed cookie value must be accepted, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestCSRFRejectsMismatchedValue proves the check is not a no-op.
func TestCSRFRejectsMismatchedValue(t *testing.T) {
	h := WithCSRF(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), nil)
	req := httptest.NewRequest("POST", "/api/anything", nil)
	req.AddCookie(&http.Cookie{Name: "wz_csrf", Value: "aaa"})
	req.Header.Set("X-CSRF-Token", "bbb")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("mismatched token must be rejected, got %d", rec.Code)
	}
}

func TestCSRFRejectsMissingHeader(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	h := WithCSRF(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), key)

	// cookie present but no header -> 403
	req := httptest.NewRequest("POST", "/api/anything", nil)
	req.AddCookie(&http.Cookie{Name: "wz_csrf", Value: "abc"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("expected 403 without header, got %d", rec.Code)
	}

	// matching header passes
	req = httptest.NewRequest("POST", "/api/anything", nil)
	req.AddCookie(&http.Cookie{Name: "wz_csrf", Value: "abc"})
	req.Header.Set("X-CSRF-Token", csrfTokenFor("abc", key))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 with valid token, got %d", rec.Code)
	}

	// GET is exempt
	req = httptest.NewRequest("GET", "/api/anything", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET must be exempt, got %d", rec.Code)
	}
}

func TestSecurityHeadersApplied(t *testing.T) {
	h := WithSecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	for name, want := range map[string]string{
		"Content-Security-Policy":    "default-src 'self'",
		"X-Content-Type-Options":     "nosniff",
		"X-Frame-Options":            "DENY",
		"Cross-Origin-Opener-Policy": "same-origin",
	} {
		if got := rec.Header().Get(name); got == "" || !stringsHasPrefix(got, want) {
			t.Errorf("%s = %q, want prefix %q", name, got, want)
		}
	}
}

func stringsHasPrefix(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}

func TestCacheManagerClear(t *testing.T) {
	c := NewCacheManager()
	defer c.Close()
	c.Set("a", 1, 0)
	c.Set("b", 2, 0)
	if n := c.Clear(); n != 2 {
		t.Fatalf("Clear removed %d, want 2", n)
	}
	if _, ok := c.Get("a"); ok {
		t.Fatal("key survived Clear")
	}
	if s := c.Stats(); s["items"].(int) != 0 {
		t.Fatalf("stats items = %v", s["items"])
	}
}
