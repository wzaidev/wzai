package webui

import (
	"compress/gzip"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/common/logger"
)

// ---------------------------------------------------------------------------
// 请求日志
// ---------------------------------------------------------------------------

// requestLogMiddleware 记录 API 请求（静态资源不记录，避免刷屏）。
func requestLogMiddleware() gin.HandlerFunc {
	log := logger.Get("webui")
	return func(c *gin.Context) {
		if !strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.Next()
			return
		}
		start := time.Now()
		c.Next()
		status := c.Writer.Status()
		if status >= 400 {
			log.Debugf("%s %s -> %d (%s)", c.Request.Method, c.Request.URL.Path, status, time.Since(start))
		}
	}
}

// securityHeadersMiddleware 添加通用安全响应头。
func securityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
		c.Next()
	}
}

// ---------------------------------------------------------------------------
// 请求体大小限制
// ---------------------------------------------------------------------------

// maxJSONBodyBytes 是 /api 非上传请求的请求体上限（16 MiB）。
//
// 上传接口（/api/files/upload）自行按配置限制体积，不受该上限影响。
const maxJSONBodyBytes = 16 << 20

// requestBodyLimitMiddleware 限制 API 请求体大小，避免超大 JSON 请求耗尽内存。
func requestBodyLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.Next()
			return
		}
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}
		if strings.HasPrefix(c.Request.URL.Path, "/api/files/upload") {
			// 文件上传由 handleFileUpload 按配置单独限制。
			c.Next()
			return
		}
		if c.Request.ContentLength > maxJSONBodyBytes {
			jsonError(c, http.StatusRequestEntityTooLarge, "body_too_large", "请求体超过大小上限")
			c.Abort()
			return
		}
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxJSONBodyBytes)
		}
		c.Next()
	}
}

// ---------------------------------------------------------------------------
// gzip 压缩
// ---------------------------------------------------------------------------

// gzipMiddleware 对文本类响应启用 gzip。
//
// 采用延迟压缩：在 WriteHeader 时依据 Content-Type 判断是否压缩，
// 因此对 JSON、HTML、JS、CSS、SVG 等文本资源都生效。
func gzipMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !strings.Contains(strings.ToLower(c.GetHeader("Accept-Encoding")), "gzip") ||
			c.Request.Method == http.MethodHead {
			c.Next()
			return
		}
		writer := &gzipResponseWriter{ResponseWriter: c.Writer}
		c.Writer = writer
		c.Next()
		writer.Close()
	}
}

// gzipResponseWriter 是支持按内容类型延迟压缩的响应写入器。
type gzipResponseWriter struct {
	gin.ResponseWriter
	gz          *gzip.Writer
	compress    bool
	wroteHeader bool
}

// WriteHeader 决定是否压缩并写出响应头。
func (w *gzipResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	if code < 300 && shouldCompress(w.Header().Get("Content-Type")) && w.Header().Get("Content-Encoding") == "" {
		w.compress = true
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.Header().Del("Content-Length")
		w.gz = gzip.NewWriter(w.ResponseWriter)
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write 写入响应体，必要时压缩。
func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.compress {
		return w.gz.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

// WriteString 写入字符串响应体。
func (w *gzipResponseWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

// Close 结束压缩流。
func (w *gzipResponseWriter) Close() {
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz = nil
	}
}

// shouldCompress 判断内容类型是否适合压缩。
func shouldCompress(contentType string) bool {
	ct := strings.ToLower(contentType)
	if ct == "" {
		return false
	}
	for _, prefix := range []string{
		"text/", "application/json", "application/javascript", "application/xml",
		"application/xhtml", "image/svg", "application/wasm",
	} {
		if strings.HasPrefix(ct, prefix) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// IP 白名单（仅反爬启用时生效，与 Python 版一致）
// ---------------------------------------------------------------------------

// allowedIPMiddleware 在启用反爬时校验 config.WebUI.AllowedIPs。
func allowedIPMiddleware(a *api) gin.HandlerFunc {
	return func(c *gin.Context) {
		if a.antiCrawlerMode() == "false" {
			c.Next()
			return
		}
		allowed := a.allowedIPs()
		if len(allowed) == 0 {
			c.Next()
			return
		}
		ip := clientIP(c, a.trustXFF())
		if ip == "" || matchIP(ip, allowed) {
			c.Next()
			return
		}
		c.String(http.StatusForbidden, "Forbidden: IP %s 不在 WebUI 允许列表中", ip)
		c.Abort()
	}
}

// antiCrawlerMode 读取反爬模式（统一小写）。
func (a *api) antiCrawlerMode() string {
	if a.deps.Config == nil {
		return "false"
	}
	cfg := a.deps.Config.Config()
	if cfg == nil {
		return "false"
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.WebUI.AntiCrawlerMode))
	if mode == "" {
		mode = "false"
	}
	return mode
}

// allowedIPs 解析配置中的 IP 白名单。
func (a *api) allowedIPs() []string {
	if a.deps.Config == nil {
		return nil
	}
	cfg := a.deps.Config.Config()
	if cfg == nil {
		return nil
	}
	raw := strings.TrimSpace(cfg.WebUI.AllowedIPs)
	if raw == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// matchIP 判断 IP 是否匹配白名单中的任意一项。
func matchIP(ip string, allowed []string) bool {
	parsed := net.ParseIP(ip)
	for _, entry := range allowed {
		if entry == "*" {
			return true
		}
		if strings.Contains(entry, "/") {
			if _, network, err := net.ParseCIDR(entry); err == nil && parsed != nil && network.Contains(parsed) {
				return true
			}
			continue
		}
		if strings.ContainsAny(entry, "*?") {
			if wildcardMatch(entry, ip) {
				return true
			}
			continue
		}
		if entry == ip {
			return true
		}
	}
	return false
}

// wildcardMatch 实现简单的通配符匹配（* 匹配任意字符）。
func wildcardMatch(pattern, value string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == value
	}
	if !strings.HasPrefix(value, parts[0]) {
		return false
	}
	rest := value[len(parts[0]):]
	for i := 1; i < len(parts)-1; i++ {
		idx := strings.Index(rest, parts[i])
		if idx < 0 {
			return false
		}
		rest = rest[idx+len(parts[i]):]
	}
	return strings.HasSuffix(rest, parts[len(parts)-1])
}

// clientIP 返回客户端 IP（不含端口），必要时信任 X-Forwarded-For。
func clientIP(c *gin.Context, trustXFF bool) string {
	if trustXFF {
		if xff := c.GetHeader("X-Forwarded-For"); xff != "" {
			if idx := strings.IndexByte(xff, ','); idx >= 0 {
				xff = xff[:idx]
			}
			if ip := strings.TrimSpace(xff); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(c.Request.RemoteAddr)
	if err != nil {
		return c.Request.RemoteAddr
	}
	return host
}

// ---------------------------------------------------------------------------
// 通用限流
// ---------------------------------------------------------------------------

// rateBucket 是单个 IP 的滑动窗口计数。
type rateBucket struct {
	windowStart time.Time
	count       int
}

// rateLimiter 是简单的按 IP 滑动窗口限流器。
type rateLimiter struct {
	mu      sync.Mutex
	entries map[string]*rateBucket
	limit   int
	window  time.Duration
}

var apiLimiter = &rateLimiter{
	entries: map[string]*rateBucket{},
	limit:   300,
	window:  time.Minute,
}

// allow 判断 IP 是否仍可继续请求。
func (l *rateLimiter) allow(ip string) bool {
	if ip == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.entries) > 4096 {
		for k, v := range l.entries {
			if now.Sub(v.windowStart) > 2*l.window {
				delete(l.entries, k)
			}
		}
	}
	b, ok := l.entries[ip]
	if !ok || now.Sub(b.windowStart) >= l.window {
		l.entries[ip] = &rateBucket{windowStart: now, count: 1}
		return true
	}
	b.count++
	return b.count <= l.limit
}

// rateLimitMiddleware 对 /api/* 做通用限流，登录接口由单独的失败限制器保护。
func rateLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.Next()
			return
		}
		ip := clientIP(c, false)
		if !apiLimiter.allow(ip) {
			c.Header("Retry-After", "60")
			jsonError(c, http.StatusTooManyRequests, "rate_limited", "请求过于频繁，请稍后重试")
			return
		}
		c.Next()
	}
}

// ---------------------------------------------------------------------------
// 反爬虫
// ---------------------------------------------------------------------------

// crawlerUAPatterns 是常见爬虫 / 脚本 UA 关键字。
var crawlerUAPatterns = []string{
	"bot", "spider", "crawl", "slurp", "scrapy", "curl/", "wget/",
	"python-requests", "python-urllib", "go-http-client", "java/", "okhttp",
	"headlesschrome", "phantomjs", "selenium", "puppeteer", "playwright",
	"ahrefs", "semrush", "mj12", "dotbot", "yandex", "baiduspider",
}

// antiCrawlerMiddleware 依据 config.WebUI.AntiCrawlerMode 做基础反爬。
//
// 模式：
//   - false：关闭
//   - loose：拦截明显的爬虫 UA（仅页面请求）
//   - basic：拦截爬虫 UA 与空 UA（仅页面请求）
//   - strict：额外要求 Accept / Accept-Language 头（页面请求）
func antiCrawlerMiddleware(a *api) gin.HandlerFunc {
	return func(c *gin.Context) {
		mode := a.antiCrawlerMode()
		if mode == "false" {
			c.Next()
			return
		}
		// API 请求交给认证与限流处理，反爬只作用于页面与静态资源。
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.Next()
			return
		}
		ua := strings.ToLower(strings.TrimSpace(c.GetHeader("User-Agent")))
		blocked := false
		switch mode {
		case "strict":
			blocked = ua == "" || looksLikeCrawler(ua) ||
				c.GetHeader("Accept") == "" || c.GetHeader("Accept-Language") == ""
		case "basic":
			blocked = ua == "" || looksLikeCrawler(ua)
		default: // loose
			blocked = looksLikeCrawler(ua)
		}
		if blocked {
			c.Writer.Header().Set("X-Robots-Tag", "noindex, nofollow, noarchive")
			c.String(http.StatusForbidden, "Forbidden: 请求被反爬策略拦截")
			c.Abort()
			return
		}
		c.Next()
	}
}

// looksLikeCrawler 判断 UA 是否像爬虫。
func looksLikeCrawler(ua string) bool {
	if ua == "" {
		return false
	}
	for _, p := range crawlerUAPatterns {
		if strings.Contains(ua, p) {
			return true
		}
	}
	return false
}
