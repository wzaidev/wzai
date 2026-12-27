package webui_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wzai/wzai/service/webui"
)

// newSmokeServer builds a running server over the real Handler() stack with
// security middleware, so the CSRF/auth/first-login chain is exercised exactly
// as production wires it in services.go.
func newSmokeServer(t *testing.T) *httptest.Server {
	t.Helper()
	svc := webui.New(nil, nil)
	if _, err := svc.EnableAuth(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	key := svc.SecurityKey()
	var h = svc.Handler()
	h = webui.WithLoginThrottle(svc.LoginLimiter(), h)
	h = svc.AuthMiddleware(h)
	h = webui.WithCSRF(h, key)
	h = webui.WithGzip(h)
	h = webui.WithBodyLimit(h)
	h = webui.WithSecurityHeaders(h)
	h = webui.WithRequestID(h)
	h = webui.WithCSRFCookie(h, key)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// TestSmokeCSRFBlocksCookielessWrites proves the real stack rejects a
// cross-site POST — the bypass that existed before WithCSRF hard-failed on a
// missing cookie.
func TestSmokeCSRFBlocksCookielessWrites(t *testing.T) {
	srv := newSmokeServer(t)
	body := strings.NewReader(`{"password":"smoke-test-pass"}`)
	req, _ := http.NewRequest("POST", srv.URL+"/api/auth/setup-root", body)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cookie-less POST = %d, want 403", resp.StatusCode)
	}
}

// TestSmokeFullLoginChain runs the whole flow a browser performs:
// page load (gets cookie) -> read the cookie -> compute the header -> login ->
// use the token on a guarded endpoint.
func TestSmokeFullLoginChain(t *testing.T) {
	// A token-free service so we can read its key to compute the header.
	tok := t.TempDir()
	svc := webui.New(nil, nil)
	if _, err := svc.EnableAuth(tok); err != nil {
		t.Fatal(err)
	}
	key := svc.SecurityKey()
	var h = svc.Handler()
	h = svc.AuthMiddleware(h)
	h = webui.WithCSRF(h, key)
	h = webui.WithCSRFCookie(h, key)
	srv := httptest.NewServer(h)
	defer srv.Close()

	cookie := csrfCookieValue(t, srv.URL)
	if cookie == "" {
		t.Fatal("no CSRF cookie issued on first load")
	}
	// Double-submit: the client echoes the cookie value exactly as it received
	// it. Nothing secret is involved — the protection comes from the same-origin
	// policy preventing a cross-site page from reading the cookie.
	header := cookie

	// 1) root password setup must now succeed
	password := "Smoke#2026-pass"
	payload, _ := json.Marshal(map[string]any{"password": password})
	req, _ := http.NewRequest("POST", srv.URL+"/api/auth/setup-root", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", header)
	req.AddCookie(&http.Cookie{Name: "wz_csrf", Value: cookie})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("setup-root = %d body=%s", resp.StatusCode, raw)
	}

	var setup struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &setup); err != nil {
		t.Fatal(err)
	}
	if setup.Data.Token == "" {
		t.Fatal("no token from setup-root")
	}

	// 2) a second setup attempt must be rejected (one-shot semantics)
	req, _ = http.NewRequest("POST", srv.URL+"/api/auth/setup-root", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", header)
	req.AddCookie(&http.Cookie{Name: "wz_csrf", Value: cookie})
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("second setup-root = %d, want 409", resp.StatusCode)
	}

	// 3) password login works and the token opens a guarded endpoint
	login, _ := json.Marshal(map[string]any{"username": "root", "password": password})
	req, _ = http.NewRequest("POST", srv.URL+"/api/auth/login", strings.NewReader(string(login)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", header)
	req.AddCookie(&http.Cookie{Name: "wz_csrf", Value: cookie})
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("login = %d body=%s", resp.StatusCode, raw)
	}
	var loginResp struct {
		Data struct {
			Token string   `json:"token"`
			Perms []string `json:"perms"`
		} `json:"data"`
	}
	json.Unmarshal(raw, &loginResp)
	if loginResp.Data.Token == "" {
		t.Fatal("login returned no token")
	}

	req, _ = http.NewRequest("GET", srv.URL+"/api/overview", nil)
	req.Header.Set("Authorization", "Bearer "+loginResp.Data.Token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/api/overview with root token = %d", resp.StatusCode)
	}
}

// csrfCookieValue performs the "page load" GET and returns the cookie value.
func csrfCookieValue(t *testing.T, base string) string {
	t.Helper()
	resp, err := http.Get(base + "/api/auth/status")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Name == "wz_csrf" {
			return c.Value
		}
	}
	return ""
}
