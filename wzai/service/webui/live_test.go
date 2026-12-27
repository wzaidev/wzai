package webui_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	serviceconfig "github.com/wzai/wzai/service/config"
	"github.com/wzai/wzai/service/webui"
)

// liveStack spins up the exact middleware chain used in services.go.
type liveStack struct {
	srv    *httptest.Server
	svc    *webui.Service
	cookie string
	header string
	token  string
}

// authenticate performs the one-shot root setup and stores the token.
func (s *liveStack) authenticate(t *testing.T) {
	t.Helper()
	code, raw := s.do(t, "POST", "/api/auth/setup-root", `{"password":"Live#2026-pass"}`)
	if code != 200 {
		t.Fatalf("setup-root: %d %s", code, raw)
	}
	var env struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	s.token = env.Data.Token
	if s.token == "" {
		t.Fatal("no token from setup-root")
	}
}

func newLiveStack(t *testing.T) *liveStack {
	t.Helper()
	svc := webui.New(nil, nil)
	if _, err := svc.EnableAuth(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	key := svc.SecurityKey()
	h := svc.Handler()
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

	st := &liveStack{srv: srv, svc: svc}
	// page load -> CSRF cookie
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Name == "wz_csrf" {
			st.cookie = c.Value
		}
	}
	if st.cookie == "" {
		t.Fatal("no CSRF cookie on page load")
	}
	// Double-submit: the browser echoes the cookie value verbatim.
	st.header = st.cookie
	return st
}

func (s *liveStack) do(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, s.srv.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", s.header)
	req.AddCookie(&http.Cookie{Name: "wz_csrf", Value: s.cookie})
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func unwrap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var env struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("bad envelope: %v (%s)", err, raw)
	}
	return env.Data
}

// TestLiveMenuGrouping proves the sidebar is grouped (接入/配置/诊断/权限) and
// that each group only exposes pages the caller can open.
func TestLiveMenuGrouping(t *testing.T) {
	st := newLiveStack(t)
	st.authenticate(t)

	code, raw := st.do(t, "GET", "/api/menu/all", "")
	if code != 200 {
		t.Fatalf("menu: %d %s", code, raw)
	}
	var wrapper struct {
		Data []map[string]any `json:"data"`
	}
	json.Unmarshal(raw, &wrapper)
	nodes := wrapper.Data

	// root has "*", so every group must be present.
	wantGroups := map[string]bool{
		"/sys-connect":  false,
		"/sys-config":   false,
		"/sys-diagnose": false,
		"/sys-admin":    false,
	}
	overview := false
	for _, n := range nodes {
		p, _ := n["path"].(string)
		if p == "/overview" {
			overview = true
		}
		if _, ok := wantGroups[p]; ok {
			wantGroups[p] = true
			kids, _ := n["children"].([]any)
			if len(kids) == 0 {
				t.Errorf("group %s has no children", p)
			}
		}
	}
	if !overview {
		t.Error("overview page missing from menu")
	}
	for g, seen := range wantGroups {
		if !seen {
			t.Errorf("group %s missing from menu", g)
		}
	}

	// homePath must point at the overview for a full-privilege user.
	code, raw = st.do(t, "GET", "/api/user/info", "")
	if code != 200 {
		t.Fatalf("user/info: %d", code)
	}
	var ui struct {
		Data struct {
			HomePath string `json:"homePath"`
		} `json:"data"`
	}
	json.Unmarshal(raw, &ui)
	if ui.Data.HomePath != "/overview" {
		t.Errorf("homePath = %q, want /overview", ui.Data.HomePath)
	}
}

// TestLiveOverviewAggregate proves /api/overview is a single round-trip that
// the dashboard can render without N+1 requests.
func TestLiveOverviewAggregate(t *testing.T) {
	st := newLiveStack(t)
	st.authenticate(t)

	code, raw := st.do(t, "GET", "/api/overview", "")
	if code != 200 {
		t.Fatalf("overview: %d %s", code, raw)
	}
	data := unwrap(t, raw)
	for _, k := range []string{"bots", "plugins", "adapters", "runtime"} {
		if _, ok := data[k]; !ok {
			t.Errorf("overview missing %q", k)
		}
	}
}

// TestLiveConfigCreateAndEdit walks the config flow: list registered configs,
// create a new one, read it, write a value, read it back.
func TestLiveConfigCreateAndEdit(t *testing.T) {
	st := newLiveStack(t)
	// Wire a real config service, like Runtime.Start does.
	cfgSvc := serviceconfig.New(t.TempDir())
	t.Cleanup(cfgSvc.Close)
	svc := st.svc
	svc.SetConfigAPI(cfgSvc)
	st.authenticate(t)

	// config index is always available (possibly empty)
	code, raw := st.do(t, "GET", "/api/plugins/configs", "")
	if code != 200 {
		t.Fatalf("configs: %d %s", code, raw)
	}

	// create
	code, raw = st.do(t, "POST", "/api/config/demo/base/register", `{"defaults":{"enabled":true,"limit":3}}`)
	if code != 200 {
		t.Fatalf("register: %d %s", code, raw)
	}

	// read back
	code, raw = st.do(t, "GET", "/api/config/demo/base", "")
	if code != 200 {
		t.Fatalf("get config: %d %s", code, raw)
	}
	if !strings.Contains(string(raw), `"enabled"`) {
		t.Errorf("defaults not persisted: %s", raw)
	}

	// the index now lists it
	code, raw = st.do(t, "GET", "/api/plugins/configs", "")
	if code != 200 || !strings.Contains(string(raw), `"demo"`) {
		t.Fatalf("config index does not list demo: %d %s", code, raw)
	}

	// update
	code, raw = st.do(t, "POST", "/api/config/demo/base", `{"limit":7}`)
	if code != 200 {
		t.Fatalf("update: %d %s", code, raw)
	}
	_, raw = st.do(t, "GET", "/api/config/demo/base", "")
	if !strings.Contains(string(raw), `7`) {
		t.Errorf("update not applied: %s", raw)
	}
}

// TestLiveFrameworkConfigRoundTrip covers dedup/prefix/owners read-modify-write
// through a stub bridge (the real one lives in services.go and needs a Runtime).
func TestLiveFrameworkConfigRoundTrip(t *testing.T) {
	st := newLiveStack(t)
	state := map[string]any{
		"prefix": ".", "log_level": "info", "owners": []any{}, "admins": []any{}, "dedup": true,
	}
	st.svc.Bridge = &webui.RuntimeBridge{
		FrameworkConfig: func() map[string]any {
			out := map[string]any{}
			for k, v := range state {
				out[k] = v
			}
			return out
		},
		FrameworkUpdate: func(patch map[string]any) error {
			for k, v := range patch {
				state[k] = v
			}
			return nil
		},
		FrameworkReload: func() error { return nil },
	}
	st.authenticate(t)

	code, raw := st.do(t, "GET", "/api/framework/config", "")
	if code != 200 {
		t.Fatalf("get framework: %d %s", code, raw)
	}
	cfg := unwrap(t, raw)
	if _, ok := cfg["dedup"]; !ok {
		t.Error("framework config should expose dedup")
	}

	code, raw = st.do(t, "POST", "/api/framework/config",
		`{"prefix":"#","owners":["111"],"admins":["222"],"dedup":false,"log_level":"debug"}`)
	if code != 200 {
		t.Fatalf("update framework: %d %s", code, raw)
	}

	_, raw = st.do(t, "GET", "/api/framework/config", "")
	cfg = unwrap(t, raw)
	if cfg["prefix"] != "#" {
		t.Errorf("prefix = %v", cfg["prefix"])
	}
	if cfg["dedup"] != false {
		t.Errorf("dedup = %v", cfg["dedup"])
	}
}

var _ = serviceconfig.ConfigRef{}
