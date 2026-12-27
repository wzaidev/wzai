package webui

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/paths"
)

// WebUI 认证相关常量。
const (
	// sessionCookieName 是会话 Cookie 名。
	// 旧版本使用 "maibot_session"，改名后旧 Cookie 失效（用户需要重新登录）。
	sessionCookieName = "wzai_session"
	sessionMaxAge     = 7 * 24 * 60 * 60 // 7 天

	tokenSourceTemporary  = "temporary"
	tokenSourceConfigured = "configured"
)

// tokenManager 负责 WebUI 访问令牌的生成、持久化与校验。
//
// 令牌保存在 <实例目录>/data/webui.json，可通过 WZAI_WEBUI_TOKEN 环境变量覆盖
// （旧的 MAIBOT_WEBUI_TOKEN 作为弃用别名仍可读）；
// 未设置固定令牌时每次启动生成临时令牌并写入日志。
type tokenManager struct {
	mu       sync.RWMutex
	path     string
	cfgMgr   *config.Manager
	token    string
	source   string
	setupOK  bool
	loaded   bool
	loadOnce sync.Once
}

// tokenFile 是 webui.json 的磁盘结构。
type tokenFile struct {
	AccessToken         string `json:"access_token"`
	TokenSource         string `json:"token_source,omitempty"`
	FirstSetupCompleted bool   `json:"first_setup_completed"`
	CreatedAt           string `json:"created_at,omitempty"`
	UpdatedAt           string `json:"updated_at,omitempty"`
}

// newTokenManager 创建令牌管理器（延迟加载）。
func newTokenManager(cfgMgr *config.Manager, path string) *tokenManager {
	if path == "" {
		path = filepath.Join(paths.Data(), "webui.json")
	}
	return &tokenManager{path: path, cfgMgr: cfgMgr}
}

// ensureLoaded 首次访问时加载或生成令牌。
func (t *tokenManager) ensureLoaded() {
	t.loadOnce.Do(func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.loaded = true

		// 环境变量优先，便于容器部署与自动化测试。
		// 新名 WZAI_WEBUI_TOKEN 优先，旧的 MAIBOT_WEBUI_TOKEN 作为弃用别名仍可读。
		if env := lookupEnv(EnvWebUIToken, legacyEnvWebUIToken); env != "" {
			t.token = env
			t.source = tokenSourceConfigured
			return
		}

		data, err := os.ReadFile(t.path)
		if err == nil {
			var tf tokenFile
			if json.Unmarshal(data, &tf) == nil && strings.TrimSpace(tf.AccessToken) != "" {
				t.token = tf.AccessToken
				t.source = tf.TokenSource
				if t.source != tokenSourceConfigured {
					t.source = tokenSourceTemporary
				}
				t.setupOK = tf.FirstSetupCompleted
				return
			}
		}
		if err := t.generateLocked(false); err != nil {
			// 令牌落盘失败时仍保留内存令牌，保证当前进程可用（重启后需重新生成）。
			logger.Get("webui").Errorf("生成 WebUI 临时访问令牌失败: %v", err)
		}
	})
}

// tokenFallbackCounter 为随机源异常时的兜底令牌提供唯一性。
var tokenFallbackCounter atomic.Uint64

// generateLocked 生成新的临时令牌并落盘（调用方需持有写锁）。
func (t *tokenManager) generateLocked(preserveSetup bool) error {
	token, err := randomAccessToken()
	if err != nil {
		// 极端情况下退化为带时间戳/进程号/计数器的摘要，
		// 避免出现全零这类可预测令牌。
		logger.Get("webui").Errorf("生成 WebUI 令牌失败: %v", err)
		seed := fmt.Sprintf("%d-%d-%d", time.Now().UnixNano(), os.Getpid(), tokenFallbackCounter.Add(1))
		sum := sha256.Sum256([]byte(seed))
		token = hex.EncodeToString(sum[:])
	}
	now := time.Now().Format(time.RFC3339)
	tf := tokenFile{
		AccessToken:         token,
		TokenSource:         tokenSourceTemporary,
		FirstSetupCompleted: preserveSetup && t.setupOK,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if err := t.saveLocked(tf); err != nil {
		return err
	}
	t.token = token
	t.source = tokenSourceTemporary
	if !preserveSetup {
		t.setupOK = false
	}
	logger.Get("webui").Infof("已生成 WebUI 临时访问令牌: %s", token)
	return nil
}

// randomAccessToken 生成 32 字节随机令牌。
func randomAccessToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("读取随机数失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// saveLocked 把令牌写入磁盘。
func (t *tokenManager) saveLocked(tf tokenFile) error {
	if err := paths.EnsureDir(filepath.Dir(t.path)); err != nil {
		return fmt.Errorf("创建 WebUI 令牌目录失败: %w", err)
	}
	data, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化 WebUI 令牌失败: %w", err)
	}
	if err := os.WriteFile(t.path, data, 0o600); err != nil {
		return fmt.Errorf("写入 WebUI 令牌失败: %w", err)
	}
	return nil
}

// Token 返回当前令牌。
func (t *tokenManager) Token() string {
	t.ensureLoaded()
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.token
}

// Source 返回令牌来源（temporary / configured）。
func (t *tokenManager) Source() string {
	t.ensureLoaded()
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.source
}

// FirstSetup 返回是否仍处于首次配置状态。
func (t *tokenManager) FirstSetup() bool {
	t.ensureLoaded()
	t.mu.RLock()
	defer t.mu.RUnlock()
	return !t.setupOK
}

// Verify 使用常量时间比较校验明文令牌。
func (t *tokenManager) Verify(token string) bool {
	if token == "" {
		return false
	}
	current := t.Token()
	if current == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(current)) == 1
}

// VerifyCookie 校验 Cookie 中的令牌（非 ASCII 令牌会做 URL 编码）。
func (t *tokenManager) VerifyCookie(token string) bool {
	if token == "" {
		return false
	}
	current := t.Token()
	if current == "" {
		return false
	}
	expected := encodeCookieToken(current)
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

// encodeCookieToken 把非 ASCII 令牌编码为可放入 Cookie 的 ASCII 字符串。
func encodeCookieToken(token string) string {
	ascii := true
	for i := 0; i < len(token); i++ {
		if token[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return token
	}
	return url.QueryEscape(token)
}

// Update 更新为自定义令牌（要求至少 10 位）。
func (t *tokenManager) Update(newToken string) error {
	if len(newToken) < 10 {
		return errInvalidToken("令牌长度至少为 10 位")
	}
	t.ensureLoaded()
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now().Format(time.RFC3339)
	tf := tokenFile{
		AccessToken:         newToken,
		TokenSource:         tokenSourceConfigured,
		FirstSetupCompleted: t.setupOK,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	// 先落盘再更新内存状态，避免写盘失败时出现“接口成功但令牌未生效”。
	if err := t.saveLocked(tf); err != nil {
		return err
	}
	t.token = newToken
	t.source = tokenSourceConfigured
	return nil
}

// Regenerate 重新生成令牌。
func (t *tokenManager) Regenerate() (string, error) {
	t.ensureLoaded()
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.generateLocked(true); err != nil {
		return "", err
	}
	return t.token, nil
}

// invalidTokenError 是令牌格式错误。
type invalidTokenError struct{ msg string }

func (e *invalidTokenError) Error() string { return e.msg }

func errInvalidToken(msg string) error { return &invalidTokenError{msg: msg} }

// secureCookie 读取配置中的 SecureCookie 开关。
func (a *api) secureCookie() bool {
	if a.deps.Config == nil {
		return false
	}
	cfg := a.deps.Config.Config()
	return cfg != nil && cfg.WebUI.SecureCookie
}

// setAuthCookie 写入 HttpOnly 会话 Cookie。
func (a *api) setAuthCookie(c *gin.Context, token string) {
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(sessionCookieName, encodeCookieToken(token), sessionMaxAge, "/", "", a.secureCookie(), true)
}

// clearAuthCookie 清除会话 Cookie。
func (a *api) clearAuthCookie(c *gin.Context) {
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(sessionCookieName, "", -1, "/", "", a.secureCookie(), true)
}

// tokenFromRequest 从 Authorization 头或 Cookie 中提取令牌。
func tokenFromRequest(c *gin.Context) string {
	header := strings.TrimSpace(c.GetHeader("Authorization"))
	if header != "" {
		if strings.HasPrefix(strings.ToLower(header), "bearer ") {
			return strings.TrimSpace(header[7:])
		}
		return header
	}
	if cookie, err := c.Cookie(sessionCookieName); err == nil {
		return cookie
	}
	return ""
}

// authMiddleware 校验请求携带的访问令牌。
//
// 说明：/api/auth/login、/api/auth/logout、/api/auth/status 注册在引擎根路径上，
// 不经过本中间件；/api/auth/update 与 /api/auth/regenerate 属于特权路由，
// 必须显式挂载本中间件并通过令牌校验。
func (a *api) authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := tokenFromRequest(c)
		ok := a.tokens.Verify(token) || a.tokens.VerifyCookie(token)
		if !ok {
			jsonError(c, http.StatusUnauthorized, "unauthorized", "未登录或令牌无效")
			return
		}
		c.Set("webui_authenticated", true)
		c.Next()
	}
}

// registerAuthRoutes 注册认证相关路由。
func registerAuthRoutes(r *gin.Engine, a *api) {
	g := r.Group("/api/auth")
	g.POST("/login", a.handleLogin)
	g.POST("/logout", a.handleLogout)
	g.GET("/status", a.handleAuthStatus)
	g.POST("/update", a.authMiddleware(), a.handleTokenUpdate)
	g.POST("/regenerate", a.authMiddleware(), a.handleTokenRegenerate)
}

// loginRequest 是登录请求体。
type loginRequest struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

// handleLogin 校验令牌并写入会话 Cookie。
func (a *api) handleLogin(c *gin.Context) {
	ip := clientIP(c, a.trustXFF())
	if blocked, _ := loginLimiter.blocked(ip); blocked {
		c.Header("Retry-After", "600")
		jsonError(c, http.StatusTooManyRequests, "too_many_attempts",
			"认证失败次数过多，您的 IP 已被临时封禁 10 分钟")
		return
	}

	var req loginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须是 JSON")
		return
	}
	token := strings.TrimSpace(req.Token)
	if token == "" {
		token = strings.TrimSpace(req.Password)
	}
	if !a.tokens.Verify(token) {
		loginLimiter.fail(ip, 5, 5*time.Minute, 10*time.Minute)
		jsonError(c, http.StatusUnauthorized, "invalid_token", "Token 无效或已过期")
		return
	}

	loginLimiter.reset(ip)
	a.setAuthCookie(c, token)
	logger.Get("webui").Infof("WebUI 登录成功: ip=%s", ip)
	c.JSON(http.StatusOK, gin.H{
		"success":               true,
		"message":               "登录成功",
		"token_source":          a.tokens.Source(),
		"is_first_setup":        a.tokens.FirstSetup(),
		"requires_custom_token": a.tokens.Source() == tokenSourceTemporary,
	})
}

// handleLogout 清除会话 Cookie。
func (a *api) handleLogout(c *gin.Context) {
	a.clearAuthCookie(c)
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已成功登出"})
}

// handleAuthStatus 返回当前认证状态（无需登录）。
func (a *api) handleAuthStatus(c *gin.Context) {
	token := tokenFromRequest(c)
	authenticated := a.tokens.Verify(token) || a.tokens.VerifyCookie(token)
	resp := gin.H{
		"authenticated":         authenticated,
		"token_source":          a.tokens.Source(),
		"requires_custom_token": a.tokens.Source() == tokenSourceTemporary,
		"first_setup_completed": !a.tokens.FirstSetup(),
	}
	if authenticated {
		resp["is_first_setup"] = a.tokens.FirstSetup()
	}
	c.JSON(http.StatusOK, resp)
}

// handleTokenUpdate 更新访问令牌。
func (a *api) handleTokenUpdate(c *gin.Context) {
	var req struct {
		NewToken string `json:"new_token"`
		Token    string `json:"token"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须是 JSON")
		return
	}
	newToken := strings.TrimSpace(req.NewToken)
	if newToken == "" {
		newToken = strings.TrimSpace(req.Token)
	}
	if err := a.tokens.Update(newToken); err != nil {
		jsonError(c, http.StatusBadRequest, "invalid_token", err.Error())
		return
	}
	a.clearAuthCookie(c)
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "令牌已更新，请重新登录"})
}

// handleTokenRegenerate 重新生成访问令牌。
func (a *api) handleTokenRegenerate(c *gin.Context) {
	token, err := a.tokens.Regenerate()
	if err != nil {
		jsonError(c, http.StatusInternalServerError, "regenerate_failed", "重新生成令牌失败: "+err.Error())
		return
	}
	a.clearAuthCookie(c)
	c.JSON(http.StatusOK, gin.H{"success": true, "token": token, "message": "令牌已重新生成"})
}

// trustXFF 读取配置中的 TrustXFF 开关。
func (a *api) trustXFF() bool {
	if a.deps.Config == nil {
		return false
	}
	cfg := a.deps.Config.Config()
	return cfg != nil && cfg.WebUI.TrustXFF
}

// ---------------------------------------------------------------------------
// 登录失败限流
// ---------------------------------------------------------------------------

// failureWindow 记录单个 IP 的失败情况。
type failureWindow struct {
	count   int
	first   time.Time
	blocked time.Time
}

// loginFailureLimiter 是登录失败次数限制器。
type loginFailureLimiter struct {
	mu      sync.Mutex
	entries map[string]*failureWindow
}

var loginLimiter = &loginFailureLimiter{entries: map[string]*failureWindow{}}

// blocked 判断 IP 是否处于封禁中，并返回剩余尝试次数。
func (l *loginFailureLimiter) blocked(ip string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked()
	e, ok := l.entries[ip]
	if !ok {
		return false, 5
	}
	if !e.blocked.IsZero() {
		if time.Now().Before(e.blocked) {
			return true, 0
		}
		delete(l.entries, ip)
		return false, 5
	}
	remaining := 5 - e.count
	if remaining < 0 {
		remaining = 0
	}
	return false, remaining
}

// fail 记录一次失败；达到阈值后封禁。
func (l *loginFailureLimiter) fail(ip string, maxFailures int, window, block time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	e, ok := l.entries[ip]
	if !ok || now.Sub(e.first) > window {
		e = &failureWindow{first: now}
		l.entries[ip] = e
	}
	e.count++
	if e.count >= maxFailures {
		e.blocked = now.Add(block)
	}
}

// reset 清除 IP 的失败记录。
func (l *loginFailureLimiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, ip)
}

// pruneLocked 清理过期记录，防止内存无限增长。
func (l *loginFailureLimiter) pruneLocked() {
	now := time.Now()
	for ip, e := range l.entries {
		if !e.blocked.IsZero() && now.After(e.blocked) {
			delete(l.entries, ip)
			continue
		}
		if e.blocked.IsZero() && now.Sub(e.first) > 30*time.Minute {
			delete(l.entries, ip)
		}
	}
}
