package webui

// End-to-end smoke test for the .auth register → web register → .auth login
// chain. Real-world flow:
//   1. bot command `.auth register` -> IssueRegister (bot-side)
//   2. human pastes the code at /api/auth/register (web-side)
//   3. bot command `.auth login` -> IssueLogin yields 5-min rotating token
//
// Test passwords come from env vars — no literal credentials in source.

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mustEnv(t *testing.T, k string) string {
	t.Helper()
	v := os.Getenv(k)
	if v == "" {
		t.Skipf("env %s not set — skipping", k)
	}
	return v
}

// TestRegisterBindLoginChain covers the full happy path.
func TestRegisterBindLoginChain(t *testing.T) {
	rootPassword := mustEnv(t, "WZ_TEST_ROOT_PASSWORD")
	alicePassword := mustEnv(t, "WZ_TEST_ALICE_PASSWORD")

	tmp := t.TempDir()
	svc := New(nil, nil)
	isNew, err := svc.EnableAuth(filepath.Join(tmp, "data", "webui"))
	if err != nil {
		t.Fatalf("EnableAuth: %v", err)
	}
	if !isNew {
		t.Fatalf("expected fresh install, isNew=%v", isNew)
	}

	// 1) initial root password setup (login page flow)
	setup, _ := json.Marshal(map[string]any{"password": rootPassword})
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/auth/setup-root", bytes.NewReader(setup)))
	if w.Code != 200 {
		t.Fatalf("setup-root: %d body=%s", w.Code, w.Body.String())
	}

	// 2) `.auth register` — bot side
	auth := svc.AuthBots()
	if auth == nil {
		t.Fatal("AuthBots nil")
	}
	code := auth.IssueRegister("onebotv11", "55512345", "Alice the QA")
	if code.Code == "" {
		t.Fatal("IssueRegister returned empty code")
	}

	// 3) web register — user pastes the code & chooses a username+password
	reg, _ := json.Marshal(map[string]any{
		"code":     code.Code,
		"username": "alice",
		"password": alicePassword,
	})
	w = httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/auth/register", bytes.NewReader(reg)))
	if w.Code != 200 {
		t.Fatalf("register: %d body=%s", w.Code, w.Body.String())
	}
	var regResp struct {
		Data struct {
			Token    string `json:"token"`
			Rotating bool   `json:"rotating"`
			User     struct {
				Name string `json:"name"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("register parse: %v body=%s", err, w.Body.String())
	}
	if regResp.Data.User.Name != "alice" {
		t.Fatalf("expected user alice, got %q", regResp.Data.User.Name)
	}
	if regResp.Data.Token == "" {
		t.Fatal("register: empty session token")
	}

	// 4) social binding was persisted (users.json on disk)
	raw, err := os.ReadFile(filepath.Join(tmp, "data", "webui", "users.json"))
	if err != nil {
		t.Fatalf("read users.json: %v", err)
	}
	var persisted struct {
		Users map[string]struct {
			Name     string `json:"name"`
			Bindings []struct {
				Adapter string `json:"adapter"`
				UserID  string `json:"userID"`
			} `json:"bindings"`
		} `json:"users"`
	}
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("parse users.json: %v", err)
	}
	alice, ok := persisted.Users["alice"]
	if !ok {
		t.Fatalf("alice absent from users.json; got users=%v", persisted.Users)
	}
	if len(alice.Bindings) != 1 ||
		alice.Bindings[0].Adapter != "onebotv11" ||
		alice.Bindings[0].UserID != "55512345" {
		t.Fatalf("binding not persisted: %+v", alice.Bindings)
	}

	// 5) `.auth login` (bot side) mints a token whose lifetime is governed
	//    by the bound user's group policy. The default `viewer` group is not
	//    rotation-enabled, so we expect a long-lived token; rotation=true
	//    groups (covered by TestIssueLoginExpiredRotation) issue 5min tokens.
	grant := auth.IssueLogin("onebotv11", "55512345")
	if grant == nil {
		t.Fatal("IssueLogin returned nil for bound user")
	}
	if grant.Username != "alice" {
		t.Fatalf("expected alice, got %q", grant.Username)
	}
	if grant.Token == "" {
		t.Fatal("empty token")
	}

	// 6) the bot-issued token is accepted on authenticated API endpoints
	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+grant.Token)
	w = httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("/api/auth/me with bot-issued token: %d body=%s", w.Code, w.Body.String())
	}

	t.Logf("PASS: register → binding persisted → IssueLogin issued token for %s", grant.Username)
}

// TestRegisterCodeOneShot verifies registration codes are redeemed exactly
// once. The bot side never re-issues; web register refuses replays.
func TestRegisterCodeOneShot(t *testing.T) {
	tmp := t.TempDir()
	svc := New(nil, nil)
	if _, err := svc.EnableAuth(filepath.Join(tmp, "data", "webui")); err != nil {
		t.Fatalf("EnableAuth: %v", err)
	}
	auth := svc.AuthBots()
	code := auth.IssueRegister("onebotv11", "424242", "tc")

	if _, err := svc.users.RedeemBotCode(code.Code); err != nil {
		t.Fatalf("first redeem: %v", err)
	}
	if _, err := svc.users.RedeemBotCode(code.Code); err == nil {
		t.Fatal("second redeem should fail (code must be one-shot)")
	}
}

// TestIssueLoginNoBinding: requesting a login token for an unbound identity
// must fail cleanly (no 500s, no panic).
func TestIssueLoginNoBinding(t *testing.T) {
	tmp := t.TempDir()
	svc := New(nil, nil)
	if _, err := svc.EnableAuth(filepath.Join(tmp, "data", "webui")); err != nil {
		t.Fatalf("EnableAuth: %v", err)
	}
	auth := svc.AuthBots()
	if g := auth.IssueLogin("onebotv11", "999"); g != nil {
		t.Fatalf("expected nil grant for unbound identity, got %+v", g)
	}
}

// TestIssueLoginExpiredRotation: a token TTL matches the user's group
// rotation flag. Viewer group with rotation=true yields ttl ≤ 5min.
func TestIssueLoginExpiredRotation(t *testing.T) {
	rootPassword := mustEnv(t, "WZ_TEST_ROOT_PASSWORD")

	tmp := t.TempDir()
	svc := New(nil, nil)
	if _, err := svc.EnableAuth(filepath.Join(tmp, "data", "webui")); err != nil {
		t.Fatalf("EnableAuth: %v", err)
	}

	// force viewer to rotation=true (admin action equivalent)
	if _, err := svc.users.UpsertGroup("viewer", []string{"overview"}, true); err != nil {
		t.Fatalf("upsert viewer: %v", err)
	}

	// setup root password to clear setup state
	setup, _ := json.Marshal(map[string]any{"password": rootPassword})
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/auth/setup-root", bytes.NewReader(setup)))
	if w.Code != 200 {
		t.Fatalf("setup-root: %d", w.Code)
	}

	// register alice via .auth register flow
	auth := svc.AuthBots()
	code := auth.IssueRegister("onebotv11", "7001", "a")

	// alicePassword must be sourced from env; read it from a separate var to
	// avoid duplicate definitions with the other test.
	alicePasswordNew := mustEnv(t, "WZ_TEST_ALICE2_PASSWORD")
	reg, _ := json.Marshal(map[string]any{
		"code":     code.Code,
		"username": "alice2",
		"password": alicePasswordNew,
	})
	w = httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/auth/register", bytes.NewReader(reg)))
	if w.Code != 200 {
		t.Fatalf("register: %d body=%s", w.Code, w.Body.String())
	}

	grant := auth.IssueLogin("onebotv11", "7001")
	if grant == nil {
		t.Fatal("IssueLogin nil")
	}
	if !grant.Rotating {
		t.Fatal("expected rotating=true (viewer group has rotation enabled)")
	}
	dur := time.Until(grant.ExpiresAt)
	if dur > 5*time.Minute || dur < 4*time.Minute {
		t.Fatalf("expected ~5min token for rotating group, got %v", dur)
	}
}
