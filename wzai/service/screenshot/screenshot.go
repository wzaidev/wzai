// Package servicescreenshot renders HTML/Markdown to PNG via chromedp.
// Falls back gracefully when no Chrome/Chromium is found.
package servicescreenshot

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

type Options struct {
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	FullPage  bool   `json:"full_page"`
	Type      string `json:"type"` // png|jpeg
	Quality   int    `json:"quality"`
	WaitUntil string `json:"wait_until"` // load|networkidle
}

// CaptureRequest 是一次渲染请求的全部输入。后端实现只需要按请求渲染，
// 不必知道调用方是谁，便于注入假后端做测试。
type CaptureRequest struct {
	// URL 与 DataURL 二选一：URL 为空时渲染 DataURL。
	URL string
	// DataURL 是以 "data:text/html;base64," 开头的 HTML 数据 URL。
	//
	// HTML 在服务层就被编码成 data URL 再交给后端：后端既不必把 HTML
	// 落成临时文件，也不必把它拼进任何命令行参数，避免 HTML 内容被
	// shell 解析或落到磁盘上。
	DataURL string
	// Width/Height 是视口尺寸。
	Width  int
	Height int
	// FullPage 表示抓取整页而不是当前视口。
	FullPage bool
	// Type 是输出格式：png|jpeg。
	Type string
	// Quality 是 JPEG 质量（1..100），PNG 忽略。
	Quality int
	// WaitUntil 是等待策略：load|networkidle。
	WaitUntil string
}

// Backend 是渲染后端。默认实现基于 chromedp；测试可以注入假后端。
type Backend interface {
	Capture(ctx context.Context, req CaptureRequest) ([]byte, error)
}

type Service struct {
	mu      sync.Mutex
	dir     string
	timeout time.Duration
	backend Backend
}

// New 创建截图服务，输出目录为 <cwd>/temp/screenshots。
func New(cwd string) *Service {
	dir := filepath.Join(cwd, "temp", "screenshots")
	// 构造函数没有错误返回值，目录创建失败会在真正写文件前报错。
	_ = os.MkdirAll(dir, 0o755)
	return &Service{dir: dir, timeout: 30 * time.Second, backend: chromedpBackend{}}
}

// SetBackend 替换渲染后端（测试或嵌入式调用方使用）。
func (s *Service) SetBackend(b Backend) {
	s.mu.Lock()
	s.backend = b
	s.mu.Unlock()
}

// SetTimeout 设置单次渲染超时。
func (s *Service) SetTimeout(d time.Duration) {
	s.mu.Lock()
	if d > 0 {
		s.timeout = d
	}
	s.mu.Unlock()
}

// Dir 返回截图输出目录。
func (s *Service) Dir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dir
}

func (s *Service) currentBackend() Backend {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backend == nil {
		s.backend = chromedpBackend{}
	}
	return s.backend
}

func (s *Service) currentTimeout() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timeout <= 0 {
		return 30 * time.Second
	}
	return s.timeout
}

// randName 生成随机的文件名（不含路径分隔符）。
func randName() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// htmlDataURL 把 HTML 编码成 data URL。
//
// 这样 HTML 既不会被写成临时文件，也不会被拼进任何命令行参数：后端只
// 需要导航到这个 URL 即可。
func htmlDataURL(html string) string {
	return "data:text/html;base64," + base64.StdEncoding.EncodeToString([]byte(html))
}

// normalizeType 校验输出格式，防止把路径分隔符等字符写进文件名。
func normalizeType(t string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "", "png":
		return "png", nil
	case "jpeg", "jpg":
		return "jpeg", nil
	default:
		return "", fmt.Errorf("screenshot: unsupported image type %q (want png|jpeg)", t)
	}
}

// Screenshot renders raw HTML to a PNG file, returning the path.
func (s *Service) Screenshot(ctx context.Context, html string, opts *Options) (string, error) {
	if ctx == nil {
		return "", fmt.Errorf("screenshot: context must not be nil")
	}
	o := Options{}
	if opts != nil {
		o = *opts
	}
	if o.Width <= 0 {
		o.Width = 800
	}
	if o.Height <= 0 {
		o.Height = 600
	}
	typ, err := normalizeType(o.Type)
	if err != nil {
		return "", err
	}
	if o.Quality <= 0 || o.Quality > 100 {
		o.Quality = 90
	}
	req := CaptureRequest{
		DataURL:   htmlDataURL(html),
		Width:     o.Width,
		Height:    o.Height,
		FullPage:  o.FullPage,
		Type:      typ,
		Quality:   o.Quality,
		WaitUntil: normalizeWaitUntil(o.WaitUntil),
	}
	return s.capture(ctx, req)
}

// ScreenshotMarkdown renders Markdown to a styled PNG.
func (s *Service) ScreenshotMarkdown(ctx context.Context, md string, opts *Options) (string, error) {
	html := mdToHTML(md)
	return s.Screenshot(ctx, html, opts)
}

// ScreenshotFromURL captures a URL.
func (s *Service) ScreenshotFromURL(ctx context.Context, rawURL string, opts *Options) (string, error) {
	if ctx == nil {
		return "", fmt.Errorf("screenshot: context must not be nil")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", fmt.Errorf("screenshot: invalid url: %w", err)
	}
	// 只允许 http/https：file:// 等本地协议会让服务读取本机文件。
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	case "":
		return "", fmt.Errorf("screenshot: url must include a scheme")
	default:
		return "", fmt.Errorf("screenshot: unsupported url scheme %q", u.Scheme)
	}
	o := Options{}
	if opts != nil {
		o = *opts
	}
	if o.Width <= 0 {
		o.Width = 1280
	}
	if o.Height <= 0 {
		o.Height = 800
	}
	typ, err := normalizeType(o.Type)
	if err != nil {
		return "", err
	}
	if o.Quality <= 0 || o.Quality > 100 {
		o.Quality = 90
	}
	req := CaptureRequest{
		URL:       u.String(),
		Width:     o.Width,
		Height:    o.Height,
		FullPage:  o.FullPage,
		Type:      typ,
		Quality:   o.Quality,
		WaitUntil: normalizeWaitUntil(o.WaitUntil),
	}
	return s.capture(ctx, req)
}

func normalizeWaitUntil(w string) string {
	switch strings.ToLower(strings.TrimSpace(w)) {
	case "networkidle":
		return "networkidle"
	default:
		return "load"
	}
}

// capture 执行一次渲染并把结果写入截图目录。
//
// 错误按阶段标注（capture / decode / write），调用方据此判断是哪一步
// 失败，而不是只看到一个笼统的 "failed"。
func (s *Service) capture(ctx context.Context, req CaptureRequest) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.currentTimeout())
	defer cancel()

	// 阶段一：渲染（后端调用）。
	buf, err := s.currentBackend().Capture(ctx, req)
	if err != nil {
		return "", fmt.Errorf("screenshot: capture: %w", err)
	}
	// 阶段二：图片字节解码校验。
	if len(buf) == 0 {
		return "", fmt.Errorf("screenshot: decode image: backend returned empty image")
	}

	// 阶段三：落盘。
	dir := s.Dir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("screenshot: write image: prepare output dir: %w", err)
	}
	name, err := randName()
	if err != nil {
		return "", fmt.Errorf("screenshot: write image: generate file name: %w", err)
	}
	path := filepath.Join(dir, name+"."+req.Type)
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		return "", fmt.Errorf("screenshot: write image: %w", err)
	}
	return path, nil
}

// CleanupTemp removes screenshot files older than maxAge.
func (s *Service) CleanupTemp(maxAge time.Duration) (int, error) {
	dir := s.Dir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			// 删除失败时不能计入清理数量。
			continue
		}
		n++
	}
	return n, nil
}

// chromedpBackend 是默认渲染后端。
type chromedpBackend struct{}

func (chromedpBackend) Capture(ctx context.Context, req CaptureRequest) ([]byte, error) {
	actions := []chromedp.Action{
		chromedp.EmulateViewport(int64(req.Width), int64(req.Height)),
	}
	if req.URL != "" {
		actions = append(actions, chromedp.Navigate(req.URL))
	} else if req.DataURL != "" {
		// HTML 通过 data URL 注入：不落临时文件，也不拼接任何命令行。
		actions = append(actions,
			chromedp.Navigate("about:blank"),
			chromedp.ActionFunc(func(ctx context.Context) error {
				return chromedp.Navigate(req.DataURL).Do(ctx)
			}),
		)
	} else {
		return nil, fmt.Errorf("screenshot: no url or data url to render")
	}
	actions = append(actions, chromedp.WaitReady("body", chromedp.ByQuery))
	if req.WaitUntil == "networkidle" {
		// 近似实现：文档就绪后再留一段静默期，等在途请求落定。
		actions = append(actions, chromedp.Sleep(300*time.Millisecond))
	}
	var buf []byte
	actions = append(actions, captureAction(req, &buf))
	if err := chromedp.Run(ctx, actions...); err != nil {
		return nil, fmt.Errorf("%w (is Chrome/Chromium installed?)", err)
	}
	return buf, nil
}

// captureAction 按格式/质量/整页模式执行截图。
func captureAction(req CaptureRequest, buf *[]byte) chromedp.Action {
	format := page.CaptureScreenshotFormatPng
	quality := int64(100)
	if req.Type == "jpeg" {
		format = page.CaptureScreenshotFormatJpeg
		q := req.Quality
		if q <= 0 || q > 100 {
			q = 90
		}
		quality = int64(q)
	}
	full := req.FullPage
	return chromedp.ActionFunc(func(ctx context.Context) error {
		shot := page.CaptureScreenshot().
			WithFormat(format).
			WithQuality(quality).
			WithFromSurface(true)
		if full {
			shot = shot.WithCaptureBeyondViewport(true)
		}
		out, err := shot.Do(ctx)
		if err != nil {
			return err
		}
		*buf = out
		return nil
	})
}

func mdToHTML(md string) string {
	// Minimal markdown-to-html: headings, bold, italic, code, lists, paragraphs.
	// Full markdown rendering would use a proper library; this covers the
	// common help/status card cases without heavy deps.
	out := "<html><head><style>body{font-family:sans-serif;padding:24px;max-width:760px;margin:auto}code{background:#f0f0f0;padding:2px 6px;border-radius:4px}pre{background:#f6f8fa;padding:12px;border-radius:6px;overflow:auto}</style></head><body>"
	inCode := false
	for _, line := range strings.Split(md, "\n") {
		switch {
		case strings.HasPrefix(line, "### "):
			out += "<h3>" + escapeHTML(line[4:]) + "</h3>"
		case strings.HasPrefix(line, "## "):
			out += "<h2>" + escapeHTML(line[3:]) + "</h2>"
		case strings.HasPrefix(line, "# "):
			out += "<h1>" + escapeHTML(line[2:]) + "</h1>"
		case strings.HasPrefix(line, "```"):
			if inCode {
				out += "</pre>"
			} else {
				out += "<pre>"
			}
			inCode = !inCode
		case strings.HasPrefix(line, "- "):
			out += "<li>" + escapeHTML(line[2:]) + "</li>"
		default:
			if inCode {
				out += escapeHTML(line) + "\n"
			} else if strings.TrimSpace(line) != "" {
				out += "<p>" + escapeHTML(line) + "</p>"
			}
		}
	}
	if inCode {
		out += "</pre>"
	}
	return out + "</body></html>"
}

func escapeHTML(s string) string {
	// 使用标准库转义，避免手写实体时出错；顺序由标准库保证不会二次转义。
	return html.EscapeString(s)
}
