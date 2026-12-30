// Package webui provides the built-in admin web UI service: an HTTP server
// serving the embedded vben5 static bundle plus a JSON API that plugins use
// to register pages and expose visual configuration.
package webui

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/wzai/wzai/internal/accounts"
	"github.com/wzai/wzai/internal/config"
	"github.com/wzai/wzai/internal/db"
)

// apiResponse is the envelope every endpoint returns. Keeping one shape means
// the frontend can decode uniformly and show field-level errors.
type apiResponse struct {
	Code int    `json:"code"` // 0 = ok, non-zero = error
	Data any    `json:"data,omitempty"`
	Msg  string `json:"msg,omitempty"`
	// Fields carries per-field validation errors (config forms).
	Fields map[string]string `json:"fields,omitempty"`
	// RequestID echoes the X-Request-Id so users can correlate with logs.
	RequestID string `json:"requestId,omitempty"`
}

// Error codes. The frontend branches on these, not on HTTP status.
const (
	CodeOK           = 0
	CodeBadRequest   = 400
	CodeUnauthorized = 401
	CodeForbidden    = 403
	CodeNotFound     = 404
	CodeConflict     = 409
	CodeInternal     = 500
	CodeBadGateway   = 502
)

func writeJSON(w http.ResponseWriter, data any) {
	writeJSONReq(w, nil, data)
}

// writeJSONReq writes a success envelope, echoing the request id when present.
func writeJSONReq(w http.ResponseWriter, r *http.Request, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	raw, _ := json.Marshal(apiResponse{Code: CodeOK, Data: data, RequestID: reqID(r)})
	w.Write(raw)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeErrorReq(w, nil, code, msg)
}

// writeErrorReq writes an error envelope with the HTTP status mirrored so
// both the browser devtools and the app see the same thing.
func writeErrorReq(w http.ResponseWriter, r *http.Request, code int, msg string) {
	if code < 400 {
		code = CodeInternal
	}
	status := code
	if status >= 600 {
		status = CodeInternal
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	raw, _ := json.Marshal(apiResponse{Code: code, Msg: msg, RequestID: reqID(r)})
	w.Write(raw)
}

// writeFields reports per-field validation errors (HTTP 422 semantics kept as
// code 400 so clients don't need a new branch).
func writeFields(w http.ResponseWriter, r *http.Request, fields map[string]string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusBadRequest)
	raw, _ := json.Marshal(apiResponse{
		Code: CodeBadRequest, Msg: "字段校验失败",
		Fields: fields, RequestID: reqID(r),
	})
	w.Write(raw)
}

// badJSON reports a malformed request body.
func badJSON(w http.ResponseWriter, r *http.Request, err error) {
	writeErrorReq(w, r, CodeBadRequest, "bad json: "+err.Error())
}

// reqID reads the caller-supplied request id (set by the middleware).
func reqID(r *http.Request) string {
	if r == nil {
		return ""
	}
	if id, ok := r.Context().Value(ctxKeyRequestID{}).(string); ok {
		return id
	}
	return r.Header.Get("X-Request-Id")
}

type ctxKeyRequestID struct{}

// PluginPage describes a plugin-provided UI page entry shown in the webui.
type PluginPage struct {
	Plugin string `json:"plugin"` // plugin name
	Title  string `json:"title"`  // menu title
	Path   string `json:"path"`   // route path, e.g. /plugins/chat
	Icon   string `json:"icon,omitempty"`
	// ConfigNames lists plugin config files editable in the UI.
	ConfigNames []string `json:"configNames,omitempty"`
	// Desc is a human-readable summary.
	Desc string `json:"desc,omitempty"`
}

// RuntimeBridge exposes framework state to the webui (set by the runtime at start).
type RuntimeBridge struct {
	// Bots returns live bot info.
	Bots func() []map[string]any
	// Plugins returns loaded plugin info.
	Plugins func() []PluginInfo
	// EnablePlugin/DisablePlugin manage plugin lifecycle. Names are validated by the runtime.
	DisablePlugin func(name string) error
	ReloadPlugin  func(name string) error
	// AI returns the AI service summary.
	AIUsage func(rangeKey string) any
	// UptimeSec returns framework uptime in seconds.
	UptimeSec func() float64
	// Config returns the framework config (sanitized).
	FrameworkConfig func() map[string]any
	// PluginCWDs returns candidate plugin directories for config.md lookup.
	PluginCWDs func(plugin string) []string
	// Adapters returns adapter definitions and their running state.
	Adapters func() []map[string]any
	// AdaptersDetailed returns adapter defs with schema, running state, instance info and current config.
	AdaptersDetailed func() []map[string]any
	// AdapterConfig returns the current raw config map for one adapter (adapters.<name>).
	AdapterConfig func(name string) map[string]any
	// AdapterUpdate persists and hot-restarts an adapter with a new config (empty map disables).
	AdapterUpdate func(name string, cfg map[string]any) error
	// AIInstances lists configured AI instances with role bindings.
	AIInstances func() []map[string]any
	// AIUpdateInstance creates/updates an AI instance (id, provider, model, baseURL, apiKey set at create time only via secrets).
	AIUpdateInstance func(inst map[string]any) error
	// AIRemoveInstance deletes an instance by id.
	AIRemoveInstance func(id string) error
	// AIBindRole maps role → instance id.
	AIBindRole func(role, instanceID string) error
	// FrameworkUpdate updates top-level framework config fields (prefix/owners/admins/log_level).
	FrameworkUpdate func(patch map[string]any) error
	// FrameworkReload re-reads wzai.yaml from disk (hot reload, no restart).
	FrameworkReload func() error
	// FrameworkRestart requests a graceful process restart. Returns an error
	// when the embedder did not wire OnRestart.
	FrameworkRestart func() error
	// BusStats returns handler/route counts per registered route.
	BusStats func() map[string]any
	// Commands lists registered commands (name, plugin, permission, usage).
	Commands func() []any
	// DedupStats returns cross-adapter dedup counters.
	DedupStats func() map[string]any
	// Health returns aggregate, non-sensitive health info merged into /api/health.
	Health func() map[string]any
	// ExternalPlugins lists external plugin/adapter permission states.
	ExternalPlugins func() []ExternalPluginInfo
	// GrantPluginPermissions grants sensitive permissions to an external plugin.
	GrantPluginPermissions func(name string, perms []string, actor string) error
	// RevokePluginPermissions revokes permissions from an external plugin.
	RevokePluginPermissions func(name string, perms []string, actor string) error
	// ReloadExternalPlugins rescans external plugins and loads newly-approved ones.
	ReloadExternalPlugins func() error
	// ReloadModelConfig re-reads model_config.toml and hot-reloads the LLM manager.
	// Nil means the file watcher (if any) will pick up changes instead.
	ReloadModelConfig func() error
	// CWD returns the deployment root directory (for market state/files).
	CWD func() string
	// ExternalDir returns the absolute directory runtime scans for external plugins.
	ExternalDir func() string
}

// ExternalPluginInfo is the webui view of one external plugin/adapter's
// permission and load state.
type ExternalPluginInfo struct {
	Name                 string   `json:"name"`
	Kind                 string   `json:"kind"`
	Version              string   `json:"version"`
	Path                 string   `json:"path"`
	Status               string   `json:"status"`
	RequestedPermissions []string `json:"requested_permissions"`
	GrantedPermissions   []string `json:"granted_permissions"`
	MissingPermissions   []string `json:"missing_permissions"`
	Error                string   `json:"error"`
	Reason               string   `json:"reason,omitempty"`
	Loaded               bool     `json:"loaded"`
	ReloadRequired       bool     `json:"reload_required,omitempty"`
	Message              string   `json:"message,omitempty"`
	ApprovedBy           string   `json:"approved_by,omitempty"`
	ApprovedAt           string   `json:"approved_at,omitempty"`
	RevokedBy            string   `json:"revoked_by,omitempty"`
	RevokedAt            string   `json:"revoked_at,omitempty"`
	UpdatedAt            string   `json:"updated_at,omitempty"`
	LastSeen             string   `json:"last_seen,omitempty"`
}

// PluginInfo is the webui view of a loaded plugin.
type PluginInfo struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	External    bool   `json:"external"`
	Priority    int    `json:"priority"`
}

// Service is the webui HTTP service.
type Service struct {
	mu     sync.RWMutex
	pages  map[string]*PluginPage // key: path
	logger *slog.Logger

	// static is the embedded vben dist bundle (may be nil until built).
	static fs.FS

	// cfgAPI bridges to the config service (set via SetConfigAPI).
	cfgAPI ConfigAPI
	// Bridge exposes runtime state.
	Bridge *RuntimeBridge
	// FileMgr / CacheMgr are the framework-level managers.
	FileMgr  *FileManager
	CacheMgr *CacheManager

	// users handles dashboard auth, sessions and user-group permissions.
	users *userManager
	// accounts is the DB-backed account & multi-agent control-plane service
	// (nil when auth runs in the legacy users.json file mode).
	accounts *accounts.Service
	// logBuffer is the ring buffer feeding /api/ws/logs.
	logs *logBuffer
	// dataDir is where webui state (users file) is persisted.
	dataDir string
	// csrfKey is the per-process HMAC key for CSRF tokens.
	csrfKey []byte
	// loginLimiter throttles credential stuffing attempts.
	loginLimiter *rateLimiter
	// webBaseURL is the externally reachable WebUI base URL used to build
	// one-time IM login/management links (defaults to http://127.0.0.1:8080).
	webBaseURL string
	// agentRuntimeStatus optionally supplies live per-agent online/routing
	// status (set by the human plugin). Keyed by agent id.
	agentRuntimeStatus func(agentID uint) map[string]any

	// Plugin market runtime state. marketRoot overrides the deployment root in
	// tests; cache is per-service and keyed by root + source URL.
	marketRoot          string
	marketHTTPClient    *http.Client
	marketFetchTimeout  time.Duration
	marketCacheTTL      time.Duration
	marketMaxIndexBytes int64
	marketMaxAssetBytes int64
	marketCacheMu       sync.Mutex
	marketCache         map[string]marketCacheEntry
}

// ConfigAPI is implemented by the config service; webui uses it to list and
// mutate plugin configs. Declared structurally (no import of the config
// package) so the dependency direction stays service-agnostic.
type ConfigAPI interface {
	GetConfig(plugin, name string) (map[string]any, bool)
	UpdateConfig(plugin, name string, updates map[string]any) error
	RegisterConfig(plugin, name string, defaults map[string]any) (map[string]any, error)
	// ListConfigs returns every (plugin, name) registered so far, letting the
	// UI build the config index without probing 404s.
	ListConfigs() [][2]string
}

// ConfigNames converts the service's list into typed pairs.
func ConfigNames(pairs [][2]string) []ConfigName {
	out := make([]ConfigName, 0, len(pairs))
	for _, p := range pairs {
		if len(p) == 2 {
			out = append(out, ConfigName{Plugin: p[0], Name: p[1]})
		}
	}
	return out
}

// ConfigName identifies one plugin config file (webui view).
type ConfigName struct {
	Plugin string `json:"plugin"`
	Name   string `json:"name"`
}

func New(logger *slog.Logger, static fs.FS) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		pages:    map[string]*PluginPage{},
		logger:   logger,
		static:   static,
		FileMgr:  NewFileManager(),
		CacheMgr: NewCacheManager(),
		logs:     newLogBuffer(2000),
	}
	s.csrfKey = make([]byte, 32)
	if _, err := rand.Read(s.csrfKey); err != nil {
		// A process-wide random key is enough; CSRF tokens die with it.
		s.csrfKey = []byte("wzai-webui-fallback-key-do-not-use")
	}
	s.loginLimiter = newRateLimiter(10*time.Minute, 20)
	s.loginLimiter.Start()
	return s
}

// SecurityKey returns the per-process HMAC key used for CSRF tokens.
func (s *Service) SecurityKey() []byte { return s.csrfKey }

// LoginLimiter exposes the brute-force throttle for login endpoints.
func (s *Service) LoginLimiter() *rateLimiter { return s.loginLimiter }

// Shutdown stops background goroutines (cache GC, login limiter reaper) so a
// test that restarts the runtime doesn't leak timers.
func (s *Service) Shutdown() {
	s.CacheMgr.Close()
	s.loginLimiter.Close()
}

// ---------- auth / logs infrastructure (below) ----------

// SetStatic swaps the embedded static bundle (used when built with/without assets).
func (s *Service) SetStatic(f fs.FS) {
	s.mu.Lock()
	s.static = f
	s.mu.Unlock()
}

// SetConfigAPI wires the config service.
func (s *Service) SetConfigAPI(api ConfigAPI) { s.cfgAPI = api }

// SetAgentRuntimeStatusProvider registers a live per-agent status provider
// used by /api/agents and /api/agents/{id}/bots to report online/routing state.
func (s *Service) SetAgentRuntimeStatusProvider(fn func(agentID uint) map[string]any) {
	s.mu.Lock()
	s.agentRuntimeStatus = fn
	s.mu.Unlock()
}

func (s *Service) agentStatus(agentID uint) map[string]any {
	s.mu.RLock()
	fn := s.agentRuntimeStatus
	s.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(agentID)
}

// Log appends to the webui log buffer (fed to /api/ws/logs).
func (s *Service) Log(level, msg string) {
	if s.logs != nil {
		s.logs.Append(level, msg)
	}
}

// EnableAuth turns on bearer auth. It prefers the deployment database when
// one is open/configured (or when a deployed bot_config.toml with [database]
// exists next to dataDir); otherwise it falls back to the legacy
// <dataDir>/users.json file store so tests and minimal embedders keep working.
func (s *Service) EnableAuth(dataDir string) (bool, error) {
	if db.IsOpen() || db.IsConfigured() {
		if gdb, err := db.Get(); err == nil && gdb != nil {
			return s.EnableAuthDB(gdb, dataDir, dataKeyDir(dataDir))
		}
	}
	// Auto-initialise the database from the deploy config when available.
	if cfg, gdb, ok := tryOpenDeployDB(dataDir); ok {
		_ = cfg
		return s.EnableAuthDB(gdb, dataDir, dataKeyDir(dataDir))
	}
	m := newUserManager(filepath.Join(dataDir, "users.json"))
	_, statErr := os.Stat(filepath.Join(dataDir, "users.json"))
	if err := m.Load(); err != nil {
		return false, err
	}
	s.users = m
	s.accounts = nil
	s.dataDir = dataDir
	return os.IsNotExist(statErr), nil
}

func dataKeyDir(dataDir string) string {
	clean := filepath.Clean(dataDir)
	parent := filepath.Dir(clean)
	if parent == "." || parent == string(filepath.Separator) {
		return clean
	}
	return parent
}

// deployRootForDataDir 从 <deploy>/data/webui 向上查找包含 config/bot_config.toml 的部署根。
func deployRootForDataDir(dataDir string) string {
	dir := filepath.Clean(dataDir)
	for i := 0; i < 4; i++ {
		if _, err := os.Stat(filepath.Join(dir, "config", "bot_config.toml")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return filepath.Dir(filepath.Clean(dataDir))
}

// tryOpenDeployDB looks for <deploy>/config/bot_config.toml relative to
// dataDir (<deploy>/data/webui) and opens the configured database.
func tryOpenDeployDB(dataDir string) (*config.Config, *gorm.DB, bool) {
	deployRoot := deployRootForDataDir(dataDir)
	configDir := filepath.Join(deployRoot, "config")
	botPath := filepath.Join(configDir, "bot_config.toml")
	if _, err := os.Stat(botPath); err != nil {
		return nil, nil, false
	}
	mgr := config.NewManagerWithPaths(botPath, filepath.Join(configDir, "model_config.toml"))
	cfg, err := mgr.Load()
	if err != nil {
		return nil, nil, false
	}
	if err := db.Configure(db.OptionsFromConfig(cfg.Database)); err != nil {
		return nil, nil, false
	}
	gdb, err := db.Open()
	if err != nil {
		return nil, nil, false
	}
	return cfg, gdb, true
}

// AuthMiddleware enforces bearer token on /api/* except /auth/* and /health.
func (s *Service) AuthMiddleware(next http.Handler) http.Handler {
	if s.users == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/auth/") || p == "/api/health" {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(p, "/api/") {
			if _, ok := s.userFromRequest(r); !ok {
				writeErrorReq(w, r, 401, "unauthorized")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// userFromRequest authenticates the caller and returns their user record.
func (s *Service) userFromRequest(r *http.Request) (*User, bool) {
	if s.users == nil {
		return nil, false
	}
	h := r.Header.Get("Authorization")
	const pre = "Bearer "
	if !strings.HasPrefix(h, pre) {
		return nil, false
	}
	return s.users.ValidateSession(strings.TrimPrefix(h, pre))
}

// requirePerm returns an error response when the caller lacks perm.
// A caller with * in their group's perm list always passes.
func (s *Service) requirePerm(w http.ResponseWriter, r *http.Request, perm string) (*User, bool) {
	u, ok := s.userFromRequest(r)
	if !ok {
		writeErrorReq(w, r, 401, "unauthorized")
		return nil, false
	}
	if u.Name == "root" {
		return u, true
	}
	for _, p := range s.users.PermsForUser(u.Name) {
		if p == "*" || p == perm {
			return u, true
		}
	}
	writeErrorReq(w, r, 403, "forbidden: missing "+perm)
	return nil, false
}

// ---------- auth API ----------

// apiAuthLogin handles username+password login, issuing a session token.
func (s *Service) apiAuthLogin(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	sess, err := s.users.LoginUser(body.Username, body.Password)
	if err != nil {
		writeErrorReq(w, r, 403, "invalid username or password")
		return
	}
	writeJSONReq(w, r, sessionView(sess, s.users.PermsForUser(sess.UserName), s.users.RotationForUser(sess.UserName)))
}

// apiAuthRegister registers a new user from a bot-issued registration code.
// The code decides which social identity gets bound on success.
func (s *Service) apiAuthRegister(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	if s.accounts != nil {
		s.apiAuthRegisterDB(w, r)
		return
	}
	var body struct {
		Code     string `json:"code"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	code, err := s.users.RedeemBotCode(body.Code)
	if err != nil {
		writeErrorReq(w, r, 403, "invalid or expired registration code")
		return
	}
	// fallback: name defaults to social identity if user leaves it blank
	name := strings.TrimSpace(body.Username)
	if name == "" {
		name = code.Adapter + "_" + code.UserID
	}
	u, err := s.users.CreateUser(name, body.Password, "viewer")
	if err != nil {
		writeErrorReq(w, r, 409, err.Error())
		return
	}
	if err := s.users.BindSocial(u.Name, code.Adapter, code.UserID, code.Nickname); err != nil {
		writeErrorReq(w, r, 409, err.Error())
		return
	}
	sess := s.users.CreateSession(u.Name, s.users.RotationForUser(u.Name))
	writeJSONReq(w, r, sessionView(sess, s.users.PermsForUser(u.Name), s.users.RotationForUser(u.Name)))
}

// apiAuthRefresh exchanges a still-valid token for a fresh one.
func (s *Service) apiAuthRefresh(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	u, ok := s.userFromRequest(r)
	if !ok {
		writeErrorReq(w, r, 401, "unauthorized")
		return
	}
	h := r.Header.Get("Authorization")
	sess, err := s.users.RefreshSession(strings.TrimPrefix(h, "Bearer "))
	if err != nil {
		writeErrorReq(w, r, 401, "session expired")
		return
	}
	writeJSONReq(w, r, sessionView(sess, s.users.PermsForUser(u.Name), s.users.RotationForUser(u.Name)))
}

// apiAuthLogout revokes the caller's session.
func (s *Service) apiAuthLogout(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		s.users.DropSession(strings.TrimPrefix(h, "Bearer "))
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

// apiAuthMe returns the caller's profile + permissions (user/info endpoint).
func (s *Service) apiAuthMe(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	u, ok := s.userFromRequest(r)
	if !ok {
		writeErrorReq(w, r, 401, "unauthorized")
		return
	}
	perms := s.users.PermsForUser(u.Name)
	resp := map[string]any{
		"user":        s.users.publicUser(u),
		"perms":       perms,
		"permissions": perms,
	}
	for k, v := range s.accountsMeExtra(u) {
		resp[k] = v
	}
	writeJSONReq(w, r, resp)
}

// issueBotToken is called by AuthBots.IssueLogin to mint a short-lived
// token for the user bound to (adapter,userID). Returns nil,false when no
// matching user exists.
func (s *Service) issueBotToken(adapter, userID string) (*tokenSession, *User, bool) {
	if s.users == nil {
		return nil, nil, false
	}
	u, ok := s.users.FindBySocial(adapter, userID)
	if !ok {
		return nil, nil, false
	}
	sess := s.users.CreateSession(u.Name, s.users.RotationForUser(u.Name))
	return sess, u, true
}

// apiAuthStatus reports whether the root password still needs configuring,
// so the login page can prompt for initial setup.
func (s *Service) apiAuthStatus(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeJSONReq(w, r, map[string]any{"enabled": false})
		return
	}
	data := map[string]any{
		"enabled":           true,
		"rootNeedsPassword": s.users.rootNeedsPassword(),
	}
	if s.accounts != nil {
		if rs, err := s.accounts.GetRegistrationSettings(); err == nil && rs != nil {
			data["registration_mode"] = rs.Mode
			data["require_approval"] = rs.RequireApproval
			data["im_require_approval"] = rs.IMRequireApproval
			data["default_group"] = rs.DefaultGroup
			data["im_default_group"] = rs.IMDefaultGroup
		}
	}
	writeJSONReq(w, r, data)
}

// apiAuthSetupRoot initializes root's password (one-shot).
func (s *Service) apiAuthSetupRoot(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	if !s.users.rootNeedsPassword() {
		writeErrorReq(w, r, 409, "root password already initialized")
		return
	}
	if err := s.users.SetPassword("root", body.Password); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	if s.accounts != nil {
		if root, err := s.accounts.GetUserByUsername("root"); err == nil {
			s.accounts.Audit(accounts.AuditEntry{ActorID: root.ID, ActorName: root.Username, Action: "auth.setup_root", TargetType: "user", TargetID: root.Username, IP: clientIP(r)})
		}
	}
	sess := s.users.CreateSession("root", s.users.RotationForUser("root"))
	writeJSONReq(w, r, sessionView(sess, s.users.PermsForUser("root"), s.users.RotationForUser("root")))
}

// sessionView is the response shape shared by login / refresh / register.
func sessionView(s *tokenSession, perms []string, rotating bool) map[string]any {
	return map[string]any{
		"token":     s.Token,
		"expiresAt": s.ExpiresAt.Format(time.RFC3339),
		"ttl":       int(s.ExpiresAt.Sub(s.CreatedAt).Seconds()),
		"rotating":  rotating,
		"user": map[string]any{
			"name": s.UserName,
		},
		"perms": perms,
	}
}

// apiWSLogs streams log lines over SSE.
func (s *Service) apiWSLogs(w http.ResponseWriter, r *http.Request) {
	if s.logs == nil {
		writeErrorReq(w, r, 500, "log buffer unavailable")
		return
	}
	s.streamLogs(w, r)
}

// RegisterPage registers a plugin page; returns an unregister func.
func (s *Service) RegisterPage(p PluginPage) func() {
	if !strings.HasPrefix(p.Path, "/") {
		p.Path = "/" + p.Path
	}
	s.mu.Lock()
	s.pages[p.Path] = &p
	s.mu.Unlock()
	s.logger.Info("webui page registered", "plugin", p.Plugin, "path", p.Path)
	return func() {
		s.mu.Lock()
		delete(s.pages, p.Path)
		s.mu.Unlock()
	}
}

// ListPages returns all registered pages.
func (s *Service) ListPages() []*PluginPage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*PluginPage, 0, len(s.pages))
	for _, p := range s.pages {
		out = append(out, p)
	}
	return out
}

// Handler returns the http.Handler for the webui (static + /api).
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, r := range s.Routes() {
		pattern, perm, h, hidden := r.Pattern, r.Perm, r.Handler, r.Hidden
		_ = hidden
		switch {
		case perm == PermPublic:
			mux.HandleFunc(pattern, h)
		case perm == "":
			mux.HandleFunc(pattern, s.requireAuth(h))
		default:
			mux.HandleFunc(pattern, s.requirePermWrap(perm, h))
		}
	}
	mux.HandleFunc("/api/ws/logs", s.apiWSLogs)
	mux.HandleFunc("/", s.serveStatic)
	return mux
}

// Routes returns the full route table. It is deliberately built on every call
// so a plugin registering pages can never miss a handler.
func (s *Service) Routes() []Route {
	return []Route{
		// ---- public: health + auth bootstrap ----
		{"GET /api/health", PermPublic, "健康检查（无需登录）", s.apiHealth, false, false},
		{"GET /api/auth/status", PermPublic, "查询是否需要初始化 root 密码", s.apiAuthStatus, false, false},
		{"POST /api/auth/setup-root", PermPublic, "初始化 root 密码（一次性）", s.apiAuthSetupRoot, false, false},
		{"POST /api/auth/login", PermPublic, "账号密码登录", s.apiAuthLogin, false, false},
		{"POST /api/auth/register", PermPublic, "注册账号（bot 注册码 / open / invite / im_auto）", s.apiAuthRegister, false, false},
		{"POST /api/auth/im-token/redeem", PermPublic, "兑换 IM 一次性令牌（登录/绑定/群管理）", s.apiAuthIMTokenRedeem, false, false},
		{"POST /api/auth/refresh", "", "续期令牌", s.apiAuthRefresh, false, false},
		{"POST /api/auth/logout", "", "注销当前会话", s.apiAuthLogout, false, false},
		{"GET /api/auth/me", "", "当前用户信息", s.apiAuthMe, false, false},

		// ---- overview ----
		{"GET /api/overview", PermOverview, "概览聚合（机器人+插件+AI+用量）", s.apiOverview, false, false},
		{"GET /api/bots", PermOverview, "在线机器人列表", s.apiBots, false, false},
		{"GET /api/runtime", PermOverview, "运行时长与 webui 版本", s.apiRuntime, false, false},

		// ---- plugins ----
		{"GET /api/plugins", PermPlugins, "已加载插件列表", s.apiLoadedPlugins, false, false},
		{"GET /api/plugins/pages", PermPlugins, "已注册的插件页面", s.apiPlugins, false, false},
		{"GET /api/plugins/external", PermPlugins, "外置插件权限与加载状态列表", s.apiExternalPlugins, false, false},
		{"POST /api/plugins/external/reload", PermPlugins, "重新扫描并加载已批准的外置插件", s.apiReloadExternalPlugins, false, false},
		{"POST /api/plugins/external/{name}/permissions/grant", PermPlugins, "授予外置插件权限", s.apiGrantExternalPluginPermissions, false, false},
		{"POST /api/plugins/external/{name}/permissions/revoke", PermPlugins, "撤销外置插件权限", s.apiRevokeExternalPluginPermissions, false, false},
		{"POST /api/plugins/{name}/reload", PermPlugins, "重载插件（含 builtin）", s.apiReloadPlugin, false, false},
		{"POST /api/plugins/{name}/disable", PermPlugins, "卸载插件", s.apiDisablePlugin, false, false},
		{"GET /api/plugins/{name}/config.md", PermPlugins, "读取插件 config.md 表单定义", s.apiPluginConfigMD, false, false},
		{"GET /api/plugins/configs", PermPlugins, "列出所有插件的可编辑配置名", s.apiListPluginConfigs, false, false},

		// ---- external plugin market ----
		{"GET /api/plugins/market/sources", PermPlugins, "插件市场索引源列表", s.apiMarketSourcesList, false, false},
		{"POST /api/plugins/market/sources", PermPlugins, "添加插件市场索引源（root/admin）", s.apiMarketSourcesAdd, false, false},
		{"DELETE /api/plugins/market/sources/{id}", PermPlugins, "删除插件市场索引源（root/admin）", s.apiMarketSourcesDelete, false, false},
		{"GET /api/plugins/market/catalog", PermPlugins, "合并的插件市场目录（?refresh=1 刷新缓存）", s.apiMarketCatalog, false, false},
		{"GET /api/plugins/market/installed", PermPlugins, "市场安装的插件列表", s.apiMarketInstalledList, false, false},
		{"POST /api/plugins/market/install", PermPlugins, "从市场安装/重装插件（root/admin）", s.apiMarketInstall, false, false},
		{"POST /api/plugins/market/update", PermPlugins, "更新市场插件（root/admin）", s.apiMarketUpdate, false, false},
		{"POST /api/plugins/market/uninstall", PermPlugins, "卸载市场安装的插件（root/admin）", s.apiMarketUninstall, false, false},

		// ---- plugin config ----
		{"GET /api/config/{plugin}/{name}", PermConfig, "读取插件配置", s.apiGetConfig, false, false},
		{"POST /api/config/{plugin}/{name}", PermConfig, "更新插件配置（热生效）", s.apiUpdateConfig, false, false},
		{"POST /api/config/{plugin}/{name}/register", PermConfig, "注册配置并写入默认值", s.apiRegisterConfig, false, false},

		// ---- cache / files ----
		{"GET /api/cache/stats", PermCache, "缓存统计", s.apiCacheStats, false, false},
		{"GET /api/cache/keys", PermCache, "缓存键列表", s.apiCacheKeys, false, false},
		{"GET /api/cache/{key}", PermCache, "读取缓存值", s.apiCacheGetValue, false, false},
		{"DELETE /api/cache/{key}", PermCache, "删除缓存键", s.apiCacheDelete, false, false},
		{"DELETE /api/cache", PermCache, "清空缓存", s.apiCacheClear, false, false},
		{"GET /api/files/list", PermFiles, "托管文件列表", s.apiFileList, false, false},
		{"DELETE /api/files/{id}", PermFiles, "删除托管文件", s.apiFileDelete, false, false},

		// ---- logs ----
		{"GET /api/logs/recent", PermLogs, "最近日志（JSON）", s.apiLogsRecent, false, false},
		{"GET /api/logs/stream", PermLogs, "日志流（SSE）", s.apiWSLogs, false, true},

		// ---- adapters ----
		{"GET /api/adapters", PermAdapters, "适配器列表（简版）", s.apiAdapters, false, false},
		{"GET /api/adapters/detailed", PermAdapters, "适配器详情（schema+实例）", s.apiAdaptersDetailed, false, false},
		{"GET /api/adapters/{name}/config", PermAdapters, "读取适配器配置", s.apiAdapterGetConfig, false, false},
		{"POST /api/adapters/{name}/config", PermAdapters, "更新并热重启适配器", s.apiAdapterUpdateConfig, false, false},

		// ---- ai ----
		{"GET /api/ai/usage", PermAI, "AI 用量汇总", s.apiAIUsage, false, false},
		{"GET /api/ai/instances", PermAI, "AI 实例列表", s.apiAIInstances, false, false},
		{"POST /api/ai/instances", PermAI, "新增/更新 AI 实例", s.apiAICreateInstance, false, false},
		{"DELETE /api/ai/instances/{id}", PermAI, "删除 AI 实例", s.apiAIRemoveInstance, false, false},
		{"POST /api/ai/roles", PermAI, "绑定角色到实例", s.apiAIBindRole, false, false},

		// ---- model providers / models / task bindings (model_config.toml) ----
		{"GET /api/model/config", PermAI, "读取模型配置（密钥仅掩码）", s.apiModelConfig, false, false},
		{"GET /api/model/presets", PermAI, "内置模型供应商预设", s.apiModelPresets, false, false},
		{"POST /api/model/providers/test", PermAI, "测试模型供应商并拉取模型列表", s.apiModelProviderTest, false, false},
		{"POST /api/model/providers", PermAI, "新增/更新模型供应商（原子保存并热重载）", s.apiModelProviderUpsert, false, false},
		{"DELETE /api/model/providers/{name}", PermAI, "删除模型供应商及其模型", s.apiModelProviderDelete, false, false},
		{"POST /api/model/models", PermAI, "新增/更新单个模型", s.apiModelModelUpsert, false, false},
		{"DELETE /api/model/models/{name}", PermAI, "删除单个模型", s.apiModelModelDelete, false, false},
		{"PUT /api/model/tasks/{task}", PermAI, "更新模型任务绑定", s.apiModelTaskUpdate, false, false},
		{"POST /api/model/reload", PermAI, "重新读取模型配置并热重载", s.apiModelReload, false, false},

		// ---- framework ----
		{"GET /api/framework/config", PermFramework, "读取框架配置", s.apiFrameworkConfig, false, false},
		{"POST /api/framework/config", PermFramework, "更新框架配置（热生效）", s.apiFrameworkUpdate, false, false},
		{"POST /api/framework/reload", PermFramework, "重新加载框架配置文件", s.apiFrameworkReload, false, false},
		{"POST /api/framework/restart", PermFramework, "优雅重启进程（写入重启标记）", s.apiFrameworkRestart, false, false},

		// ---- diagnostics ----
		{"GET /api/bus/stats", PermBus, "事件总线/中间件统计", s.apiBusStats, false, false},
		{"GET /api/commands", PermBus, "命令目录", s.apiCommands, false, false},
		{"GET /api/dedup/stats", PermBus, "跨适配器去重计数", s.apiDedupStats, false, false},
		{"GET /api/schema/perms", PermBus, "权限与路由清单（前端据此渲染）", s.apiSchemaPerms, false, false},

		// ---- vben layout shims (session required) ----
		{"GET /api/user/info", "", "当前用户（vben 布局）", s.apiVbenUserInfo, false, false},
		{"GET /api/menu/all", "", "菜单树（按权限过滤）", s.apiVbenMenuAll, false, false},

		// ---- registration settings & invites (root) ----
		{"GET /api/registration/settings", "", "读取注册策略（root）", s.apiRegistrationGet, false, false},
		{"PUT /api/registration/settings", "", "更新注册策略（root）", s.apiRegistrationUpdate, false, false},
		{"GET /api/invites", "", "邀请码列表（root）", s.apiInvitesList, false, false},
		{"POST /api/invites", "", "创建邀请码（root）", s.apiInvitesCreate, false, false},
		{"POST /api/invites/{id}/revoke", "", "吊销邀请码（root）", s.apiInviteRevoke, false, false},
		{"DELETE /api/invites/{id}", "", "删除邀请码（root）", s.apiInviteDelete, false, false},

		// ---- current user IM identities ----
		{"GET /api/me/im-identities", "", "我的 IM 身份列表", s.apiMeIMList, false, false},
		{"POST /api/me/im-identities", "", "绑定 IM 身份（或兑换绑定令牌）", s.apiMeIMBind, false, false},
		{"DELETE /api/me/im-identities/{platform}/{imUserID}", "", "解绑 IM 身份", s.apiMeIMUnbind, false, false},
		{"POST /api/me/im-identities/merge", "", "合并 IM 身份到当前账号", s.apiMeIMMerge, false, false},

		// ---- agents / members / bots / group overrides / sandboxes ----
		{"GET /api/agents", "", "Agent 列表（root 默认全部）", s.apiAgentsList, false, false},
		{"POST /api/agents", "", "创建 Agent", s.apiAgentsCreate, false, false},
		{"POST /api/agents/invites/accept", "", "接受 Agent 邀请令牌", s.apiAgentInviteAccept, false, false},
		{"GET /api/agents/{id}", "", "Agent 详情（敏感项掩码）", s.apiAgentGet, false, false},
		{"PATCH /api/agents/{id}", "", "更新 Agent（Admin+）", s.apiAgentPatch, false, false},
		{"DELETE /api/agents/{id}", "", "删除 Agent（Owner/root）", s.apiAgentDelete, false, false},
		{"POST /api/agents/{id}/config/reveal", "", "揭示 Agent 敏感配置（需密码二次验证）", s.apiAgentRevealConfig, false, false},
		{"GET /api/agents/{id}/members", "", "Agent 成员列表（Viewer+）", s.apiAgentMembersList, false, false},
		{"POST /api/agents/{id}/members", "", "添加 Agent 成员（Owner/root）", s.apiAgentMembersAdd, false, false},
		{"PATCH /api/agents/{id}/members/{userID}", "", "调整成员角色（Owner/root）", s.apiAgentMemberUpdate, false, false},
		{"DELETE /api/agents/{id}/members/{userID}", "", "移除成员（Owner/root）", s.apiAgentMemberDelete, false, false},
		{"POST /api/agents/{id}/transfer", "", "转移 Agent 所有权（Owner/root）", s.apiAgentTransfer, false, false},
		{"POST /api/agents/{id}/invites", "", "创建 Agent 成员邀请（Owner/root）", s.apiAgentInviteCreate, false, false},
		{"GET /api/agents/{id}/bots", "", "Agent 机器人绑定列表", s.apiAgentBotsList, false, false},
		{"POST /api/agents/{id}/bots", "", "绑定机器人（Admin+）", s.apiAgentBotsAdd, false, false},
		{"PATCH /api/agents/{id}/bots/{botID}", "", "更新机器人绑定（Admin+）", s.apiAgentBotUpdate, false, false},
		{"DELETE /api/agents/{id}/bots/{botID}", "", "解绑机器人（Admin+）", s.apiAgentBotDelete, false, false},
		{"GET /api/agents/{id}/groups", "", "群覆盖配置列表", s.apiAgentGroupsList, false, false},
		{"GET /api/agents/{id}/groups/{platform}/{groupID}", "", "读取群覆盖配置（api_key 掩码）", s.apiAgentGroupGet, false, false},
		{"PUT /api/agents/{id}/groups/{platform}/{groupID}", "", "写入群覆盖配置/群级模型（Admin+/群管理员）", s.apiAgentGroupPut, false, false},
		{"DELETE /api/agents/{id}/groups/{platform}/{groupID}", "", "删除群覆盖配置", s.apiAgentGroupDelete, false, false},
		{"POST /api/agents/{id}/groups/{platform}/{groupID}/verify-admin", "", "校验 IM 身份在该群是否 owner/admin", s.apiAgentGroupVerifyAdmin, false, false},
		{"POST /api/agents/{id}/groups/{platform}/{groupID}/reveal", "", "揭示群级模型 api_key（需密码+审计）", s.apiAgentGroupReveal, false, false},
		{"GET /api/agents/{id}/sandboxes", "", "SSH 沙盒目标列表（掩码）", s.apiAgentSandboxesList, false, false},
		{"POST /api/agents/{id}/sandboxes", "", "新增 SSH 沙盒目标（Admin+）", s.apiAgentSandboxCreate, false, false},
		{"GET /api/agents/{id}/sandboxes/{sandboxID}", "", "SSH 沙盒目标详情（掩码）", s.apiAgentSandboxGet, false, false},
		{"PATCH /api/agents/{id}/sandboxes/{sandboxID}", "", "更新 SSH 沙盒目标（Admin+）", s.apiAgentSandboxPatch, false, false},
		{"DELETE /api/agents/{id}/sandboxes/{sandboxID}", "", "删除 SSH 沙盒目标（Admin+）", s.apiAgentSandboxDelete, false, false},
		{"POST /api/agents/{id}/sandboxes/{sandboxID}/reveal", "", "揭示沙盒凭据（需密码+审计）", s.apiAgentSandboxReveal, false, false},

		// ---- audit & global policies ----
		{"GET /api/audit-logs", "", "审计日志（root 全部 / 普通用户按权限过滤）", s.apiAuditLogs, false, false},
		{"GET /api/policies/{key}", "", "读取全局策略/配额（root）", s.apiPolicyGet, false, false},
		{"PUT /api/policies/{key}", "", "更新全局策略/配额（root）", s.apiPolicyPut, false, false},

		// ---- admin: users / groups / sessions ----
		{"GET /api/users", PermAdmin, "用户列表", s.apiAdminListUsers, false, false},
		{"GET /api/users/{id}", PermAdmin, "用户详情", s.apiUserGet, false, false},
		{"PATCH /api/users/{id}", PermAdmin, "更新用户（密码/禁用/角色/审批）", s.apiUserPatch, false, false},
		{"POST /api/users/{id}/disable", PermAdmin, "禁用用户", s.apiUserSetDisabled(true), false, false},
		{"POST /api/users/{id}/enable", PermAdmin, "启用用户", s.apiUserSetDisabled(false), false, false},
		{"POST /api/users/{id}/approve", PermAdmin, "审批通过/变更状态", s.apiUserApprove, false, false},
		{"POST /api/users/{id}/reset-password", PermAdmin, "重置用户密码", s.apiUserResetPassword, false, false},
		{"GET /api/users/{id}/im-identities", PermAdmin, "用户 IM 身份列表", s.apiUserIMList, false, false},
		{"POST /api/users/{id}/im-identities", PermAdmin, "为用户绑定 IM 身份", s.apiUserIMBind, false, false},
		{"DELETE /api/users/{id}/im-identities/{platform}/{imUserID}", PermAdmin, "解绑用户 IM 身份", s.apiUserIMUnbind, false, false},
		{"POST /api/users", PermAdmin, "创建用户", s.apiAdminCreateUser, false, false},
		{"POST /api/users/{name}/password", PermAdmin, "重设密码", s.apiAdminSetPassword, false, false},
		{"POST /api/users/{name}/group", PermAdmin, "调整用户组", s.apiAdminSetGroup, false, false},
		{"DELETE /api/users/{name}", PermAdmin, "删除用户", s.apiAdminDeleteUser, false, false},
		{"POST /api/users/{name}/unbind", PermAdmin, "解绑社交身份", s.apiAdminUnbind, false, false},
		{"GET /api/groups", PermAdmin, "用户组列表", s.apiAdminListGroups, false, false},
		{"POST /api/groups", PermAdmin, "新增/更新用户组", s.apiAdminUpsertGroup, false, false},
		{"DELETE /api/groups/{name}", PermAdmin, "删除用户组", s.apiAdminDeleteGroup, false, false},
		{"GET /api/sessions", PermAdmin, "活动会话列表", s.apiAdminListSessions, false, false},
		{"DELETE /api/sessions/{token}", PermAdmin, "强制下线会话", s.apiAdminDropSession, false, false},
	}
}

// requireAuth enforces a valid session and nothing more.
func (s *Service) requireAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.userFromRequest(r); !ok {
			writeErrorReq(w, r, 401, "unauthorized")
			return
		}
		h(w, r)
	}
}

// guard wraps a handler with a per-permission auth check.
func (s *Service) guard(perm string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requirePerm(w, r, perm); !ok {
			return
		}
		h(w, r)
	}
}

// apiVbenUserInfo returns a vben-compatible user info blob (drives the layout).
// homePath is computed from the caller's real permissions instead of a fixed
// value, so a viewer no longer lands on a page they can't open.
func (s *Service) apiVbenUserInfo(w http.ResponseWriter, r *http.Request) {
	u, ok := s.userFromRequest(r)
	if !ok {
		writeErrorReq(w, r, 401, "unauthorized")
		return
	}
	perms := s.users.PermsForUser(u.Name)
	set := map[string]bool{}
	for _, p := range perms {
		set[p] = true
	}
	writeJSONReq(w, r, map[string]any{
		"userId":   u.Name,
		"username": u.Name,
		"realName": u.Name,
		"avatar":   "",
		"desc":     "用户组: " + u.Group,
		"roles":    perms,
		"homePath": homePathFor(set),
	})
}

// permsToRoles maps concrete perms to the legacy role strings vben expects.
func permsToRoles(perms []string) []string {
	out := make([]string, 0, len(perms))
	out = append(out, perms...)
	return out
}

// apiVbenMenuAll generates the route tree based on the caller's permission set.
func (s *Service) apiVbenMenuAll(w http.ResponseWriter, r *http.Request) {
	u, ok := s.userFromRequest(r)
	if !ok {
		writeErrorReq(w, r, 401, "unauthorized")
		return
	}
	perms := map[string]bool{}
	for _, p := range s.users.PermsForUser(u.Name) {
		perms[p] = true
	}
	writeJSONReq(w, r, buildMenuTree(perms, s.ListPages()))
}

func (s *Service) serveStatic(w http.ResponseWriter, r *http.Request) {
	// Unknown API paths must never fall through to the SPA: they are a client
	// bug, and answering 200-with-HTML (or 503-when-unbuilt) makes the
	// frontend's error handling lie.
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeErrorReq(w, r, CodeNotFound, "no such endpoint: "+r.URL.Path)
		return
	}
	s.mu.RLock()
	static := s.static
	s.mu.RUnlock()
	if static == nil {
		http.Error(w, "webui assets are not embedded in this build", http.StatusServiceUnavailable)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	if _, err := fs.Stat(static, path); err != nil {
		// SPA fallback
		path = "index.html"
	}
	http.ServeFileFS(w, r, static, path)
}

// ---------- API handlers ----------

func (s *Service) apiInfo(w http.ResponseWriter, r *http.Request) {
	writeJSONReq(w, r, map[string]any{
		"name":    "wzai webui",
		"version": "1.0.0",
	})
}

// apiHealth is the public health check. When a runtime bridge supplies an
// aggregate health map, its (non-sensitive) fields are merged into the payload;
// reserved fields ok/time cannot be overridden by the bridge.
func (s *Service) apiHealth(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"ok": true, "time": time.Now().Unix()}
	if s.Bridge != nil && s.Bridge.Health != nil {
		for k, v := range s.Bridge.Health() {
			if k == "ok" || k == "time" || v == nil {
				continue
			}
			out[k] = v
		}
	}
	writeJSONReq(w, r, out)
}

func (s *Service) apiPlugins(w http.ResponseWriter, r *http.Request) {
	writeJSONReq(w, r, s.ListPages())
}

// apiOverview is the single call the dashboard landing page makes: bots,
// plugins, adapters, AI usage and framework config in one round-trip.
func (s *Service) apiOverview(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"bots":     []any{},
		"plugins":  []any{},
		"adapters": []any{},
		"runtime":  s.apiRuntimeData(),
	}
	if s.Bridge != nil {
		if s.Bridge.Bots != nil {
			out["bots"] = s.Bridge.Bots()
		}
		if s.Bridge.Plugins != nil {
			out["plugins"] = s.Bridge.Plugins()
		}
		if s.Bridge.AdaptersDetailed != nil {
			out["adapters"] = s.Bridge.AdaptersDetailed()
		}
		if s.Bridge.AIUsage != nil {
			out["ai"] = s.Bridge.AIUsage("today")
		}
		if s.Bridge.UptimeSec != nil {
			out["uptime_sec"] = s.Bridge.UptimeSec()
		}
		if s.Bridge.BusStats != nil {
			out["bus"] = s.Bridge.BusStats()
		}
	}
	writeJSONReq(w, r, out)
}

func (s *Service) apiRuntimeData() map[string]any {
	var uptime float64
	if s.Bridge != nil && s.Bridge.UptimeSec != nil {
		uptime = s.Bridge.UptimeSec()
	}
	return map[string]any{
		"uptime_sec": uptime,
		"webui":      WebUIVersion,
		"go":         runtimeVersion(),
	}
}

// apiSchemaPerms returns the permission catalogue and every route, so the UI
// renders menus and docs from the same source the server enforces.
func (s *Service) apiSchemaPerms(w http.ResponseWriter, r *http.Request) {
	u, _ := s.userFromRequest(r)
	granted := map[string]bool{}
	if u != nil {
		for _, p := range s.users.PermsForUser(u.Name) {
			granted[p] = true
		}
	}
	perms := make([]map[string]any, 0, len(AllPerms))
	for _, p := range AllPerms {
		perms = append(perms, map[string]any{
			"key":     p,
			"label":   PermLabels[p],
			"granted": granted["*"] || granted[p],
		})
	}
	routes := make([]map[string]any, 0, len(s.Routes()))
	for _, rt := range s.Routes() {
		if rt.Hidden {
			continue
		}
		routes = append(routes, map[string]any{
			"pattern": rt.Pattern,
			"perm":    rt.Perm,
			"summary": rt.Summary,
		})
	}
	writeJSONReq(w, r, map[string]any{"perms": perms, "routes": routes})
}

// apiFrameworkReload re-reads wzai.yaml without a restart.
func (s *Service) apiFrameworkReload(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.FrameworkReload == nil {
		writeErrorReq(w, r, CodeInternal, "framework reload unavailable")
		return
	}
	if err := s.Bridge.FrameworkReload(); err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

// apiFrameworkRestart asks the embedder to restart the process (the webui
// itself will drop for a few seconds; the UI is expected to poll /api/health).
func (s *Service) apiFrameworkRestart(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.FrameworkRestart == nil {
		writeErrorReq(w, r, CodeInternal, "restart not supported by this host")
		return
	}
	if err := s.Bridge.FrameworkRestart(); err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

// apiListPluginConfigs returns, per plugin, the config files it registered so
// the config page can list them without a probe-and-404 loop.
func (s *Service) apiListPluginConfigs(w http.ResponseWriter, r *http.Request) {
	if s.cfgAPI == nil {
		writeJSONReq(w, r, []any{})
		return
	}
	names := s.cfgAPI.ListConfigs()
	byPlugin := map[string][]string{}
	for _, c := range names {
		byPlugin[c[0]] = append(byPlugin[c[0]], c[1])
	}
	out := make([]map[string]any, 0, len(byPlugin))
	for plugin, cfgs := range byPlugin {
		sort.Strings(cfgs)
		out = append(out, map[string]any{"plugin": plugin, "configs": cfgs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["plugin"].(string) < out[j]["plugin"].(string) })
	writeJSONReq(w, r, out)
}

// apiCacheGetValue reads a cached value (JSON-serialisable ones only).
func (s *Service) apiCacheGetValue(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	v, expires, ok := s.CacheMgr.GetDetailed(key)
	if !ok {
		writeErrorReq(w, r, CodeNotFound, "cache key not found")
		return
	}
	out := map[string]any{"value": v}
	if !expires.IsZero() {
		out["expires"] = expires
	}
	writeJSONReq(w, r, out)
}

// apiCacheClear flushes the whole cache.
func (s *Service) apiCacheClear(w http.ResponseWriter, r *http.Request) {
	n := s.CacheMgr.Clear()
	writeJSONReq(w, r, map[string]any{"removed": n})
}

func (s *Service) apiGetConfig(w http.ResponseWriter, r *http.Request) {
	if s.cfgAPI == nil {
		writeErrorReq(w, r, 500, "config service unavailable")
		return
	}
	plugin := r.PathValue("plugin")
	name := r.PathValue("name")
	cfg, ok := s.cfgAPI.GetConfig(plugin, name)
	if !ok {
		writeErrorReq(w, r, 404, fmt.Sprintf("config %s/%s not found", plugin, name))
		return
	}
	writeJSONReq(w, r, cfg)
}

func (s *Service) apiUpdateConfig(w http.ResponseWriter, r *http.Request) {
	if s.cfgAPI == nil {
		writeErrorReq(w, r, 500, "config service unavailable")
		return
	}
	plugin := r.PathValue("plugin")
	name := r.PathValue("name")
	var updates map[string]any
	if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
		writeErrorReq(w, r, 400, "bad json: "+err.Error())
		return
	}
	if err := s.cfgAPI.UpdateConfig(plugin, name, updates); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiFileList(w http.ResponseWriter, r *http.Request) {
	writeJSONReq(w, r, s.FileMgr.List())
}

func (s *Service) apiCacheStats(w http.ResponseWriter, r *http.Request) {
	writeJSONReq(w, r, s.CacheMgr.Stats())
}

func (s *Service) apiCacheKeys(w http.ResponseWriter, r *http.Request) {
	writeJSONReq(w, r, s.CacheMgr.Keys())
}

func (s *Service) apiCacheDelete(w http.ResponseWriter, r *http.Request) {
	s.CacheMgr.Delete(r.PathValue("key"))
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiFileDelete(w http.ResponseWriter, r *http.Request) {
	s.FileMgr.Remove(r.PathValue("id"))
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiRegisterConfig(w http.ResponseWriter, r *http.Request) {
	if s.cfgAPI == nil {
		writeErrorReq(w, r, 500, "config service unavailable")
		return
	}
	var body struct {
		Defaults map[string]any `json:"defaults"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json: "+err.Error())
		return
	}
	cfg, err := s.cfgAPI.RegisterConfig(r.PathValue("plugin"), r.PathValue("name"), body.Defaults)
	if err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, cfg)
}

func (s *Service) apiBots(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.Bots == nil {
		writeJSONReq(w, r, []any{})
		return
	}
	writeJSONReq(w, r, s.Bridge.Bots())
}

func (s *Service) apiLoadedPlugins(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.Plugins == nil {
		writeJSONReq(w, r, []PluginInfo{})
		return
	}
	writeJSONReq(w, r, s.Bridge.Plugins())
}

func (s *Service) apiDisablePlugin(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.DisablePlugin == nil {
		writeErrorReq(w, r, 500, "plugin manager unavailable")
		return
	}
	if err := s.Bridge.DisablePlugin(r.PathValue("name")); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiReloadPlugin(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.ReloadPlugin == nil {
		writeErrorReq(w, r, 500, "plugin manager unavailable")
		return
	}
	if err := s.Bridge.ReloadPlugin(r.PathValue("name")); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiFrameworkConfig(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.FrameworkConfig == nil {
		writeJSONReq(w, r, map[string]any{})
		return
	}
	writeJSONReq(w, r, s.Bridge.FrameworkConfig())
}

func (s *Service) apiRuntime(w http.ResponseWriter, r *http.Request) {
	var uptime float64
	if s.Bridge != nil && s.Bridge.UptimeSec != nil {
		uptime = s.Bridge.UptimeSec()
	}
	writeJSONReq(w, r, map[string]any{
		"uptime_sec": uptime,
		"webui":      "1.0.0",
	})
}

func (s *Service) apiAIUsage(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.AIUsage == nil {
		writeJSONReq(w, r, map[string]any{})
		return
	}
	writeJSONReq(w, r, s.Bridge.AIUsage(r.URL.Query().Get("range")))
}

func (s *Service) apiAIInstances(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.AIInstances == nil {
		writeJSONReq(w, r, []any{})
		return
	}
	writeJSONReq(w, r, s.Bridge.AIInstances())
}

func (s *Service) apiAICreateInstance(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.AIUpdateInstance == nil {
		writeErrorReq(w, r, 500, "AI management unavailable")
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json: "+err.Error())
		return
	}
	if err := s.Bridge.AIUpdateInstance(body); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAIRemoveInstance(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.AIRemoveInstance == nil {
		writeErrorReq(w, r, 500, "AI management unavailable")
		return
	}
	if err := s.Bridge.AIRemoveInstance(r.PathValue("id")); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAIBindRole(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.AIBindRole == nil {
		writeErrorReq(w, r, 500, "AI management unavailable")
		return
	}
	var body struct {
		Role       string `json:"role"`
		InstanceID string `json:"instanceID"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	if err := s.Bridge.AIBindRole(body.Role, body.InstanceID); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAdapters(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.Adapters == nil {
		writeJSONReq(w, r, []any{})
		return
	}
	writeJSONReq(w, r, s.Bridge.Adapters())
}

func (s *Service) apiAdaptersDetailed(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.AdaptersDetailed == nil {
		writeJSONReq(w, r, []any{})
		return
	}
	writeJSONReq(w, r, s.Bridge.AdaptersDetailed())
}

func (s *Service) apiAdapterGetConfig(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.AdapterConfig == nil {
		writeErrorReq(w, r, 500, "adapter config unavailable")
		return
	}
	name := r.PathValue("name")
	cfg := s.Bridge.AdapterConfig(name)
	if cfg == nil {
		cfg = map[string]any{}
	}
	writeJSONReq(w, r, cfg)
}

func (s *Service) apiAdapterUpdateConfig(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.AdapterUpdate == nil {
		writeErrorReq(w, r, 500, "adapter config write unavailable")
		return
	}
	name := r.PathValue("name")
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	// body may wrap config in "config" or be the config itself
	cfg := body
	if inner, ok := body["config"].(map[string]any); ok && len(body) == 1 {
		cfg = inner
	}
	if err := s.Bridge.AdapterUpdate(name, cfg); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiFrameworkUpdate(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.FrameworkUpdate == nil {
		writeErrorReq(w, r, 500, "framework config write unavailable")
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	if err := s.Bridge.FrameworkUpdate(body); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiBusStats(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.BusStats == nil {
		writeJSONReq(w, r, map[string]any{})
		return
	}
	writeJSONReq(w, r, s.Bridge.BusStats())
}

// apiCommands lists every registered command for the webui command page.
func (s *Service) apiCommands(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.Commands == nil {
		writeJSONReq(w, r, []any{})
		return
	}
	writeJSONReq(w, r, s.Bridge.Commands())
}

// apiDedupStats exposes cross-adapter dedup counters.
func (s *Service) apiDedupStats(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.DedupStats == nil {
		writeJSONReq(w, r, map[string]any{})
		return
	}
	writeJSONReq(w, r, s.Bridge.DedupStats())
}

// apiLogsRecent returns the most recent log lines (for the notification bell).
func (s *Service) apiLogsRecent(w http.ResponseWriter, r *http.Request) {
	if s.logs == nil {
		writeJSONReq(w, r, []any{})
		return
	}
	lines := s.logs.Recent(20)
	// only return WARN/ERROR for the notification badge
	out := []logLine{}
	for _, l := range lines {
		if l.Level == "WARN" || l.Level == "ERROR" {
			out = append(out, l)
		}
	}
	writeJSONReq(w, r, out)
}

// apiPluginConfigMD returns the parsed config.md for a plugin, or 404.
func (s *Service) apiPluginConfigMD(w http.ResponseWriter, r *http.Request) {
	plugin := r.PathValue("name")
	// look up config.md in the plugin's directory
	var paths []string
	if s.Bridge != nil && s.Bridge.PluginCWDs != nil {
		paths = s.Bridge.PluginCWDs(plugin)
	} else {
		paths = []string{
			filepath.Join("plugins", plugin),
			filepath.Join("plugin", plugin),
		}
	}
	for _, dir := range paths {
		p := filepath.Join(dir, "config.md")
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		page, err := ParseConfigDocs(plugin, string(raw))
		if err != nil {
			writeErrorReq(w, r, 500, err.Error())
			return
		}
		writeJSONReq(w, r, page)
		return
	}
	writeErrorReq(w, r, 404, "config.md not found for plugin "+plugin)
}

// ---------- menu tree ----------

// menuNode is a RouteRecordStringComponent-compatible route node.
type menuNode struct {
	Name      string         `json:"name"`
	Path      string         `json:"path"`
	Component string         `json:"component,omitempty"`
	Meta      map[string]any `json:"meta,omitempty"`
	Children  []*menuNode    `json:"children,omitempty"`
	Redirect  string         `json:"redirect,omitempty"`
}

// sysPage describes one system page. The menu tree, the docs and the frontend
// route table are all derived from this list.
type sysPage struct {
	Perm  string
	Path  string
	Name  string
	Title string
	Icon  string
	Group string // 接入 | 配置 | 诊断 | 权限
	// Component is the page component path relative to src/views, WITHOUT the
	// .vue suffix (vben appends it). It must match a real file or the backend
	// menu renders a 404 — see packages/utils/generate-routes-backend.ts.
	Component string
	Summary   string
}

// menuGroups defines the sidebar order and each group's metadata. One place to
// change categorization — the frontend route table keeps the same grouping.
var menuGroups = []struct {
	Key   string
	Title string
	Icon  string
	Order int
}{
	{"connect", "接入管理", "lucide:plug-zap", 0},
	{"config", "配置管理", "lucide:settings-2", 1},
	{"diagnose", "诊断与日志", "lucide:search-check", 2},
	{"admin", "用户与权限", "lucide:shield-check", 3},
}

var sysPages = []sysPage{
	// 接入管理：bot 怎么连进来
	{PermAdapters, "adapters", "AdapterManager", "适配器", "lucide:plug", "connect",
		"/system/adapters", "实例详情与热重载"},
	{PermAI, "ai", "AIManager", "AI 服务", "lucide:sparkles", "connect",
		"/system/ai", "实例、模型与角色绑定"},

	// 配置管理：一切可调参数
	{PermConfig, "config", "ConfigCenter", "插件配置", "lucide:database", "config",
		"/system/config-center", "按插件编辑配置（热生效）"},
	{PermFramework, "framework", "FrameworkConfig", "框架配置", "lucide:settings", "config",
		"/system/framework-config", "prefix/owners/admins/log_level/dedup"},

	// 诊断与日志：出问题看什么
	{PermLogs, "logs", "LogViewer", "日志", "lucide:file-text", "diagnose",
		"/system/logs", "实时日志流（含断线重连）"},
	{PermBus, "bus", "BusMonitor", "事件与命令", "lucide:radio", "diagnose",
		"/system/bus", "路由/中间件/命令/去重"},
	{PermCache, "cache", "CacheManager", "缓存", "lucide:hard-drive", "diagnose",
		"/system/cache", "查看与清理共享缓存"},
	{PermFiles, "files", "FileManager", "文件", "lucide:folder", "diagnose",
		"/system/files", "托管文件（截图/上传）"},

	// 用户与权限
	{PermAdmin, "users", "UserAdmin", "用户与用户组", "lucide:users", "admin",
		"/system/users", "账号、用户组与会话"},
	{PermPlugins, "plugins", "PluginManager", "插件管理", "lucide:blocks", "admin",
		"/system/plugins", "列表、重载、卸载插件"},
}

// buildMenuTree returns the vben route tree. Sidebar structure:
//
//	概览 (single page, always visible)
//	接入管理 / 配置管理 / 诊断与日志 / 用户与权限  ← grouped pages
//	插件 (plugin pages + config)
//
// Every node carries an explicit component path because accessMode=backend
// makes this tree the ONLY route source: the static route modules are ignored
// (packages/utils/src/helpers/generate-routes-backend.ts). A wrong component
// path renders the 404 fallback, so it must match a real file under src/views.
func buildMenuTree(perms map[string]bool, pluginPages []*PluginPage) []*menuNode {
	has := func(p string) bool { return perms["*"] || perms[p] }

	out := []*menuNode{}

	// Overview as a top-level single page — the most-clicked destination gets
	// the shortest path in the menu.
	if has(PermOverview) {
		out = append(out, &menuNode{
			Name: "Overview", Path: "/overview", Component: "/system/overview",
			Meta: map[string]any{"icon": "lucide:activity", "order": -1, "title": "运行概览"},
		})
	}

	// Grouped system pages.
	for _, g := range menuGroups {
		var children []*menuNode
		for _, p := range sysPages {
			if p.Group != g.Key || !has(p.Perm) {
				continue
			}
			children = append(children, &menuNode{
				Name: p.Name, Path: p.Path, Component: p.Component,
				Meta: map[string]any{"icon": p.Icon, "title": p.Title},
			})
		}
		if len(children) == 0 {
			continue // the whole group is invisible to this caller
		}
		out = append(out, &menuNode{
			Name:     "Sys" + strings.ToUpper(g.Key[:1]) + g.Key[1:],
			Path:     "/sys-" + g.Key,
			Meta:     map[string]any{"icon": g.Icon, "order": g.Order, "title": g.Title},
			Redirect: "/sys-" + g.Key + "/" + children[0].Path,
			Children: children,
		})
	}

	// Plugin group: registered pages + config editor.
	if has(PermPlugins) {
		plugChildren := []*menuNode{
			{Name: "PluginList", Path: "", Component: "/plugins/index",
				Meta: map[string]any{"icon": "lucide:list", "title": "插件页面"}},
			{Name: "PluginConfig", Path: "config/:plugin/:name", Component: "/plugins/config",
				Meta: map[string]any{"icon": "lucide:settings", "title": "插件配置", "hideInMenu": true}},
		}
		seen := map[string]bool{}
		for _, p := range pluginPages {
			if seen[p.Path] {
				continue // two plugins claiming the same path: first wins
			}
			seen[p.Path] = true
			title := p.Title
			if title == "" {
				title = p.Plugin
			}
			icon := p.Icon
			if icon == "" {
				icon = "lucide:puzzle"
			}
			plugChildren = append(plugChildren, &menuNode{
				Name:      "PluginPage:" + p.Path,
				Path:      strings.TrimPrefix(p.Path, "/plugins/"),
				Component: "/plugins/index",
				Meta:      map[string]any{"icon": icon, "title": title},
			})
		}
		out = append(out, &menuNode{
			Name: "Plugins", Path: "/plugins",
			Meta:     map[string]any{"icon": "lucide:puzzle", "order": 5, "title": "插件"},
			Redirect: "/plugins",
			Children: plugChildren,
		})
	}

	// Fallback landing page. vben's Root route redirects to
	// preferences.app.defaultHomePath (/dashboard) and the guard falls back to
	// it too; in backend mode nothing else registers that path, so without this
	// node a user landing on "/" gets a 404.
	out = append(out, &menuNode{
		Name: "Dashboard", Path: "/dashboard", Component: "/dashboard/workspace/index",
		Meta: map[string]any{"hideInMenu": true, "icon": "carbon:workspace", "title": "工作台"},
	})

	// Infrastructure pages the layout links to (user dropdown → 个人中心,
	// footer → 关于). They are hidden from the sidebar but must exist, because
	// backend mode makes this tree the only route source.
	out = append(out,
		&menuNode{
			Name: "Profile", Path: "/profile", Component: "/_core/profile/index",
			Meta: map[string]any{"hideInMenu": true, "icon": "lucide:user", "title": "个人中心"},
		},
		&menuNode{
			Name: "About", Path: "/about", Component: "/_core/about/index",
			Meta: map[string]any{"hideInMenu": true, "icon": "lucide:info", "title": "关于"},
		},
	)

	return out
}

// homePathFor picks a landing page the caller can actually open.
func homePathFor(perms map[string]bool) string {
	has := func(p string) bool { return perms["*"] || perms[p] }
	if has(PermOverview) {
		return "/overview"
	}
	for _, g := range menuGroups {
		for _, p := range sysPages {
			if p.Group == g.Key && has(p.Perm) {
				return "/sys-" + g.Key + "/" + p.Path
			}
		}
	}
	if has(PermPlugins) {
		return "/plugins"
	}
	return "/dashboard"
}

// ---------- admin API: users / groups / sessions ----------

func (s *Service) apiAdminListUsers(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	out := []map[string]any{}
	for _, u := range s.users.ListUsers() {
		out = append(out, s.users.publicUser(u))
	}
	writeJSONReq(w, r, out)
}

func (s *Service) apiAdminCreateUser(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	var body struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		Group    string `json:"group"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	if body.Group == "" {
		body.Group = "viewer"
	}
	if s.accounts != nil && body.Group == "super" {
		if actor, ok := s.currentAccount(r); !ok || !actor.IsRoot {
			writeErrorReq(w, r, 403, "forbidden: only root may create super accounts")
			return
		}
	}
	u, err := s.users.CreateUser(body.Name, body.Password, body.Group)
	if err != nil {
		writeErrorReq(w, r, 409, err.Error())
		return
	}
	out := map[string]any{"name": u.Name, "group": u.Group, "createdAt": u.CreatedAt}
	if s.accounts != nil {
		if row, ferr := s.accounts.GetUserByUsername(u.Name); ferr == nil {
			out["id"] = row.ID
			out["displayName"] = row.DisplayName
			out["isRoot"] = row.IsRoot
			out["disabled"] = row.Disabled
			out["status"] = row.Status
		}
	}
	writeJSONReq(w, r, out)
}

func (s *Service) apiAdminSetPassword(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	targetRef := r.PathValue("name")
	if s.accounts != nil {
		actor, _ := s.currentAccount(r)
		if target, ferr := s.accounts.FindUser(targetRef); ferr == nil {
			targetRef = target.Username
			if target.IsRoot && (actor == nil || !actor.IsRoot) {
				writeErrorReq(w, r, 403, "forbidden: only root may change root password")
				return
			}
		}
	}
	if err := s.users.SetPassword(targetRef, body.Password); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAdminSetGroup(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	var body struct {
		Group string `json:"group"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	if err := s.users.SetUserGroup(r.PathValue("name"), body.Group); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAdminDeleteUser(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	ref := r.PathValue("name")
	if s.accounts != nil {
		if target, ferr := s.accounts.FindUser(ref); ferr == nil {
			ref = target.Username
		}
	}
	if err := s.users.DeleteUser(ref); err != nil {
		writeErrorReq(w, r, 409, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAdminUnbind(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	var body struct {
		Adapter string `json:"adapter"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	targetRef := r.PathValue("name")
	if s.accounts != nil {
		actor, _ := s.currentAccount(r)
		if target, ferr := s.accounts.FindUser(targetRef); ferr == nil {
			targetRef = target.Username
			if target.IsRoot && (actor == nil || !actor.IsRoot) {
				writeErrorReq(w, r, 403, "forbidden: only root may modify root bindings")
				return
			}
		}
	}
	if err := s.users.UnbindSocial(targetRef, body.Adapter); err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAdminListGroups(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	groups := s.users.ListGroups()
	out := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		out = append(out, map[string]any{
			"name": g.Name, "perms": g.Perms, "builtIn": g.BuiltIn, "rotation": g.Rotation,
		})
	}
	writeJSONReq(w, r, out)
}

func (s *Service) apiAdminUpsertGroup(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	var body struct {
		Name     string   `json:"name"`
		Perms    []string `json:"perms"`
		Rotation bool     `json:"rotation"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErrorReq(w, r, 400, "bad json")
		return
	}
	g, err := s.users.UpsertGroup(body.Name, body.Perms, body.Rotation)
	if err != nil {
		writeErrorReq(w, r, 500, err.Error())
		return
	}
	writeJSONReq(w, r, g)
}

func (s *Service) apiAdminDeleteGroup(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	if err := s.users.DeleteGroup(r.PathValue("name")); err != nil {
		writeErrorReq(w, r, 409, err.Error())
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAdminListSessions(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	writeJSONReq(w, r, s.users.ListSessions())
}

func (s *Service) apiAdminDropSession(w http.ResponseWriter, r *http.Request) {
	if s.users == nil {
		writeErrorReq(w, r, 500, "auth not enabled")
		return
	}
	s.users.DropSession(r.PathValue("token"))
	writeJSONReq(w, r, map[string]any{"ok": true})
}
