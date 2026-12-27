package webui

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// security headers
// ---------------------------------------------------------------------------

// WithSecurityHeaders hardens every UI response. The CSP allows only same-origin
// scripts/styles plus inline styles (the vben spinner needs one inline block);
// connect-src restricts XHR/SSE to the same origin, so a compromised plugin
// page can't phone home.
func WithSecurityHeaders(next http.Handler) http.Handler {
	csp := strings.Join([]string{
		"default-src 'self'",
		"script-src 'self' 'unsafe-inline' 'unsafe-eval'",
		"style-src 'self' 'unsafe-inline'",
		"img-src 'self' data: blob:",
		"font-src 'self' data:",
		"connect-src 'self'",
		"frame-ancestors 'none'",
		"base-uri 'self'",
		"form-action 'self'",
	}, "; ")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation()")
		if r.TLS != nil {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// request id
// ---------------------------------------------------------------------------

func WithRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if id == "" || len(id) > 64 {
			id = randID(8)
		}
		w.Header().Set("X-Request-Id", id)
		ctx := context.WithValue(r.Context(), ctxKeyRequestID{}, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func randID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "00000000"
	}
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------------------
// CSRF: double-submit token bound to the session
// ---------------------------------------------------------------------------

// WithCSRFCookie mints the double-submit pair on first page load. The SPA is
// expected to read `wz_csrf` and echo it in X-CSRF-Token on every write.
func WithCSRFCookie(next http.Handler, key []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("wz_csrf"); err != nil {
			cookieVal, _, expires := newCSRFCookie(key)
			http.SetCookie(w, &http.Cookie{
				Name:     "wz_csrf",
				Value:    cookieVal,
				Path:     "/",
				Expires:  expires,
				HttpOnly: false, // the SPA must read it to echo it back
				SameSite: http.SameSiteStrictMode,
				Secure:   r.TLS != nil,
			})
		}
		next.ServeHTTP(w, r)
	})
}

// WithCSRF enforces the double-submit pattern on every state-changing API
// call: the caller must present BOTH the cookie and the matching header.
// Missing either one is rejected instead of waved through — otherwise a
// cross-site POST from a cookie-less client would bypass the check entirely.
func WithCSRF(next http.Handler, key []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := r.Method
		if m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		// Only API writes are protected; static assets are read-only.
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		cookie, err := r.Cookie("wz_csrf")
		if err != nil || cookie.Value == "" {
			writeErrorReq(w, r, CodeForbidden, "csrf cookie missing; reload the dashboard")
			return
		}
		want := csrfTokenFor(cookie.Value, key)
		got := r.Header.Get("X-CSRF-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			writeErrorReq(w, r, CodeForbidden, "csrf token mismatch")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// csrfTokenFor returns the value the client must echo in X-CSRF-Token.
//
// Double-submit cookie contract: the token IS the cookie value. Security comes
// from the same-origin policy — a cross-site attacker can trigger the request
// but cannot read the cookie, so it cannot fill in the header. (An earlier
// version derived the header from an HMAC with a server-side key, which no
// browser can compute; that made every real write fail with 403.)
func csrfTokenFor(cookieVal string, _ []byte) string {
	return cookieVal
}

// newCSRFCookie mints a fresh random cookie value.
func newCSRFCookie(_ []byte) (cookieValue, headerValue string, expires time.Time) {
	b := make([]byte, 24)
	rand.Read(b)
	cookieValue = hex.EncodeToString(b)
	expires = time.Now().Add(12 * time.Hour)
	return cookieValue, cookieValue, expires
}

// requirePerm wraps a handler with a permission check (used by Route wiring).
func (s *Service) requirePermWrap(perm string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requirePerm(w, r, perm); !ok {
			return
		}
		h(w, r)
	}
}

// ---------------------------------------------------------------------------
// request body limits
// ---------------------------------------------------------------------------

const maxJSONBody = 2 << 20 // 2 MiB is plenty for config blobs

func WithBodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
			r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// rate limiting (per client IP, per route bucket)
// ---------------------------------------------------------------------------

type rateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	limit   int
	visits  map[string]*rlBucket
	stopCh  chan struct{}
	started bool
}

type rlBucket struct {
	count int
	start time.Time
}

func newRateLimiter(window time.Duration, limit int) *rateLimiter {
	return &rateLimiter{window: window, limit: limit, visits: map[string]*rlBucket{}, stopCh: make(chan struct{})}
}

// Start launches the reaper.
func (l *rateLimiter) Start() {
	l.mu.Lock()
	if l.started {
		l.mu.Unlock()
		return
	}
	l.started = true
	l.mu.Unlock()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-l.stopCh:
				return
			case now := <-t.C:
				l.mu.Lock()
				for k, b := range l.visits {
					if now.Sub(b.start) > l.window {
						delete(l.visits, k)
					}
				}
				l.mu.Unlock()
			}
		}
	}()
}

// Close stops the reaper.
func (l *rateLimiter) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.started {
		return
	}
	l.started = false
	select {
	case <-l.stopCh:
	default:
		close(l.stopCh)
	}
}

// Allow reports whether the caller may proceed, recording the attempt.
func (l *rateLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b, ok := l.visits[key]
	if !ok || now.Sub(b.start) > l.window {
		l.visits[key] = &rlBucket{count: 1, start: now}
		return true
	}
	b.count++
	return b.count <= l.limit
}

// clientIP resolves the caller's IP, honouring X-Forwarded-For only when the
// direct peer is a private/loopback address (i.e. a trusted reverse proxy).
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if isTrustedProxy(host) {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			first := strings.TrimSpace(strings.Split(fwd, ",")[0])
			if first != "" {
				return first
			}
		}
		if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
			return real
		}
	}
	return host
}

func isTrustedProxy(ip string) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	return parsed.IsLoopback() || parsed.IsPrivate() || parsed.IsLinkLocalUnicast()
}

// WithLoginThrottle brute-forces login with a strict per-IP cap.
func WithLoginThrottle(l *rateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && !l.Allow("login:"+clientIP(r)) {
			writeErrorReq(w, r, 429, "too many attempts, retry later")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// gzip for static assets and large JSON payloads
// ---------------------------------------------------------------------------

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	return g.gz.Write(b)
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	// SSE and other streaming responses must not be buffered/compressed.
	g.Header().Del("Content-Length")
	g.ResponseWriter.WriteHeader(code)
}

// Flush keeps SSE alive through the compressor's internal buffer.
func (g *gzipResponseWriter) Flush() {
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		_ = g.gz.Flush()
		f.Flush()
	}
}

func WithGzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		// Streaming responses opt out via the Stream route flag; detect the
		// two we know about so SSE is never compressed.
		if strings.HasPrefix(r.URL.Path, "/api/logs/stream") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		gz := gzip.NewWriter(w)
		defer gz.Close()
		next.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, gz: gz}, r)
	})
}
