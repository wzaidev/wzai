// Package webui 实现 wzai 的 Web 控制台（Gin 路由 + 内嵌静态资源）。
//
// 对应 Python 版 src/webui/：
//   - app.py           应用工厂、静态资源、gzip、反爬
//   - routes.py        /api 路由总入口
//   - core/auth.py     会话 Cookie 认证
//   - core/security.py Token 管理
//   - logs_ws.py       日志 WebSocket
//
// 设计约束：
//   - 所有数据都来自真实数据源（数据库 / 配置 / 日志 / 服务接口），不返回 501 占位。
//   - 可选服务（记忆内核、插件宿主、MCP、表情、搜索、文件、聊天发送）通过本地接口注入，
//     未注入时对应路由返回 503 并给出清晰提示，而不是让整个应用启动失败。
package webui

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/emoji"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/mcp"
	"github.com/maibot/maibot/internal/memory/store"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
	"github.com/maibot/maibot/internal/websearch"
)

//go:embed static
var embeddedStatic embed.FS

// MemoryKernel 是长期记忆内核（A_Memorix）在 WebUI 侧使用的最小接口。
//
// 该接口在本地声明，避免 WebUI 直接依赖记忆内核的具体实现；
// 只要 *kernel.Kernel 满足这些方法即可注入。
type MemoryKernel interface {
	Search(ctx context.Context, query string, limit int, opts map[string]any) ([]contracts.MemoryHit, error)
	Stats(ctx context.Context) (map[string]any, error)
	ListParagraphs(offset, limit int) ([]store.Paragraph, int64, error)
	DeleteParagraph(hash string) error
}

// PluginHost 是插件运行时在 WebUI 侧使用的最小接口。
type PluginHost interface {
	SortedPluginIDs() []string
	IsPluginEnabled(pluginID string) bool
	EnablePlugin(ctx context.Context, pluginID string) error
	DisablePlugin(ctx context.Context, pluginID string) error
	PluginLoadStatuses() map[string]string
	PluginLoadFailureReasons() map[string]string
	DiscoverPlugins(hostVersion, sdkVersion string, forceCompat bool) []pluginruntime.DiscoveredPlugin
}

// MCPService 是 MCP 服务在 WebUI 侧使用的最小接口。
type MCPService interface {
	GetStatusSnapshot() mcp.Status
	Reload(ctx context.Context, mcpCfg config.MCPConfig, host *mcp.HostCallbacks) error
}

// EmojiManager 是表情包管理器在 WebUI 侧使用的最小接口。
type EmojiManager interface {
	LoadFromDB(ctx context.Context) error
	GetByHash(hash string) *emoji.EmojiRecord
}

// WebSearchService 是统一联网搜索服务接口。
type WebSearchService interface {
	ExecuteSearch(ctx context.Context, query string, maxResults int) (*websearch.SearchResult, error)
}

// FileService 是文件服务接口（上传登记与读取）。
type FileService interface {
	RegisterBytes(name string, data []byte, mime string) (string, error)
	Stat(fileRef string) (*db.FileAsset, error)
	Open(fileRef string) (io.ReadCloser, error)
}

// ChatSender 把 WebUI 输入的一条文本注入聊天链路。
//
// 返回值为平台消息 ID（可为空）。未注入时 /api/chat/session/:id/send 返回 503。
type ChatSender interface {
	SendText(ctx context.Context, sessionID, text string) (string, error)
}

// Deps 是 WebUI 的依赖集合。
//
// Config/DB/LLM 为必需依赖；其余为可选依赖，允许为 nil。
type Deps struct {
	Config *config.Manager
	DB     *gorm.DB
	LLM    *llm.Manager

	Memory    MemoryKernel
	Plugins   PluginHost
	MCP       MCPService
	Emoji     EmojiManager
	WebSearch WebSearchService
	Files     FileService
	Chat      ChatSender
	// Skills 是技能系统（可选；未注入时 /api/skills* 返回 503）。
	Skills SkillService
	// Approval 是命令审批门（可选；未注入时 /api/approval* 返回 503）。
	Approval ApprovalService
	// Delivery 是投递账本（可选；未注入时 /api/delivery* 返回 503）。
	Delivery DeliveryLedgerService
	// DeliveryResume 是**人工触发续传**的服务（可选；未注入时
	// /api/delivery/resumable 与 /api/delivery/:id/resume 返回 503）。
	//
	// ⚠️ 续传**只由人显式触发** ✓ —— 注入它**不会**让任何投递自动重发 ✓。
	DeliveryResume DeliveryResumeService

	// StartTime 用于计算运行时长，零值表示使用 Server 创建时间。
	StartTime time.Time
	// TokenPath 覆盖 WebUI Token 文件路径（默认 <实例目录>/data/webui.json）。
	TokenPath string
}

// api 是路由处理器共享的运行时状态。
type api struct {
	deps      Deps
	startTime time.Time
	restart   atomic.Bool
	tokens    *tokenManager
	news      *newsCache
}

var ginOnce sync.Once

// Router 构造 WebUI 的 Gin 引擎。
//
// staticFS 为 nil 时使用 go:embed 内嵌的 static 目录；
// 传入自定义 fs.FS 时按其根目录下的 static 子目录提供静态资源（便于测试）。
func Router(deps Deps, staticFS fs.FS) *gin.Engine {
	return routerFromAPI(newAPI(deps), staticFS)
}

// newAPI 构造路由共享状态。
func newAPI(deps Deps) *api {
	start := deps.StartTime
	if start.IsZero() {
		start = time.Now()
	}
	return &api{
		deps:      deps,
		startTime: start,
		tokens:    newTokenManager(deps.Config, deps.TokenPath),
		news:      newNewsCache(),
	}
}

// routerFromAPI 基于共享状态构造 Gin 引擎。
func routerFromAPI(a *api, staticFS fs.FS) *gin.Engine {
	ginOnce.Do(func() { gin.SetMode(gin.ReleaseMode) })
	if staticFS == nil {
		staticFS = embeddedStatic
	}

	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(requestLogMiddleware())
	r.Use(securityHeadersMiddleware())
	r.Use(requestBodyLimitMiddleware())
	r.Use(gzipMiddleware())
	r.Use(allowedIPMiddleware(a))
	r.Use(rateLimitMiddleware())
	r.Use(antiCrawlerMiddleware(a))

	registerAuthRoutes(r, a)
	registerAPIRoutes(r, a)
	registerStaticRoutes(r, staticFS)
	return r
}

// registerAPIRoutes 注册除认证外的全部 /api 路由。
func registerAPIRoutes(r *gin.Engine, a *api) {
	g := r.Group("/api", a.authMiddleware())
	g.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "healthy", "service": "wzai WebUI"})
	})
	g.GET("/version", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"config_version":       config.ConfigVersion,
			"model_config_version": config.ModelConfigVersion,
		})
	})

	registerChatRoutes(g, a)
	registerConfigRoutes(g, a)
	registerModelRoutes(g, a)
	registerStatisticsRoutes(g, a)
	registerDataRoutes(g, a)
	registerSkillRoutes(g, a)
	registerApprovalRoutes(g, a)
	registerDeliveryRoutes(g, a)
	registerMemoryRoutes(g, a)
	registerLogRoutes(g, a)
	registerSystemRoutes(g, a)
	registerIntegrationRoutes(g, a)
}

// registerStaticRoutes 注册静态资源、首页与 SPA 回退。
func registerStaticRoutes(r *gin.Engine, staticFS fs.FS) {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		logger.Get("webui").Errorf("内嵌静态资源不可用: %v", err)
		return
	}
	fileServer := http.FileServer(http.FS(sub))

	r.GET("/static/*filepath", gin.WrapH(http.StripPrefix("/static", fileServer)))
	r.GET("/robots.txt", func(c *gin.Context) {
		c.Header("Content-Type", "text/plain; charset=utf-8")
		c.Header("X-Robots-Tag", "noindex, nofollow, noarchive")
		c.String(http.StatusOK, "User-agent: *\nDisallow: /\n")
	})
	r.GET("/favicon.ico", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	serveIndex := func(c *gin.Context) {
		data, readErr := fs.ReadFile(sub, "index.html")
		if readErr != nil {
			c.String(http.StatusInternalServerError, "WebUI 静态资源缺失")
			return
		}
		c.Header("Cache-Control", "no-cache")
		c.Header("X-Robots-Tag", "noindex, nofollow, noarchive")
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	}
	r.GET("/", serveIndex)

	// SPA 回退：/api 前缀保持 404，其余路径优先返回真实文件，否则回退 index.html。
	r.NoRoute(func(c *gin.Context) {
		p := c.Request.URL.Path
		if p == "/api" || strings.HasPrefix(p, "/api/") {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found", "message": "接口不存在"})
			return
		}
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "method_not_allowed"})
			return
		}
		rel := strings.TrimPrefix(p, "/")
		if rel != "" {
			if info, statErr := fs.Stat(sub, rel); statErr == nil && !info.IsDir() {
				if strings.HasSuffix(rel, ".html") {
					c.Header("Cache-Control", "no-cache")
					c.Header("X-Robots-Tag", "noindex, nofollow, noarchive")
				}
				fileServer.ServeHTTP(c.Writer, c.Request)
				return
			}
		}
		serveIndex(c)
	})
}

// ---------------------------------------------------------------------------
// Server
// ---------------------------------------------------------------------------

// Server 是 WebUI 的 HTTP 服务封装。
type Server struct {
	deps    Deps
	api     *api
	handler http.Handler

	mu       sync.Mutex
	httpSrv  *http.Server
	listener net.Listener
}

// New 创建 WebUI 服务实例。
func New(deps Deps) *Server {
	if deps.StartTime.IsZero() {
		deps.StartTime = time.Now()
	}
	a := newAPI(deps)
	return &Server{
		deps:    deps,
		api:     a,
		handler: routerFromAPI(a, nil),
	}
}

// Handler 返回底层 http.Handler（测试与嵌入使用）。
func (s *Server) Handler() http.Handler { return s.handler }

// RestartRequested 返回是否收到重启请求（由 /api/system/restart 置位）。
func (s *Server) RestartRequested() bool { return s.api.restart.Load() }

// RequestRestart 置位重启标志。
func (s *Server) RequestRestart() { s.api.restart.Store(true) }

// Start 按 config.HTTP 绑定地址并开始服务，直到 ctx 取消或服务出错。
// 当 config.WebUI.Enabled 为 false 时只等待 ctx 结束，不监听端口。
func (s *Server) Start(ctx context.Context) error {
	cfg := s.config()
	if cfg != nil && !cfg.WebUI.Enabled {
		logger.Get("webui").Info("WebUI 已在配置中关闭，跳过启动")
		<-ctx.Done()
		return nil
	}

	host, port := "0.0.0.0", 8010
	if cfg != nil {
		if strings.TrimSpace(cfg.HTTP.Host) != "" {
			host = cfg.HTTP.Host
		}
		if cfg.HTTP.Port > 0 {
			port = cfg.HTTP.Port
		}
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("WebUI 监听 %s 失败: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	s.mu.Lock()
	s.listener = ln
	s.httpSrv = srv
	s.mu.Unlock()

	logger.Get("webui").Infof("WebUI 已启动: http://%s", addr)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("WebUI 关闭失败: %w", err)
		}
		return nil
	case serveErr := <-errCh:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return fmt.Errorf("WebUI 服务异常退出: %w", serveErr)
		}
		return nil
	}
}

// Stop 优雅关闭 WebUI 服务。
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	srv := s.httpSrv
	s.httpSrv = nil
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return srv.Shutdown(ctx)
}

// config 安全返回当前配置。
func (s *Server) config() *config.Config {
	if s.deps.Config == nil {
		return nil
	}
	return s.deps.Config.Config()
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

// gdb 返回数据库句柄：优先使用注入的 Deps.DB，否则回退到全局单例。
func (a *api) gdb() (*gorm.DB, error) {
	if a.deps.DB != nil {
		return a.deps.DB, nil
	}
	return db.Get()
}

// uptime 返回服务运行时长（秒）。
func (a *api) uptime() float64 {
	return time.Since(a.startTime).Seconds()
}

// jsonError 输出统一错误结构。
func jsonError(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": code, "message": message})
}

// notImplemented503 用于可选依赖未注入的场景。
func notImplemented503(c *gin.Context, feature string) {
	jsonError(c, http.StatusServiceUnavailable, "service_unavailable",
		feature+" 未启用或未注入，请在主程序中完成装配后重试")
}

// queryInt 解析查询参数中的整数。
func queryInt(c *gin.Context, key string, def, min, max int) int {
	raw := strings.TrimSpace(c.Query(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < min {
		return min
	}
	if max > 0 && v > max {
		return max
	}
	return v
}

// pageParams 解析分页参数（page 从 1 开始）。
func pageParams(c *gin.Context, defaultSize int) (page, size, offset int) {
	page = queryInt(c, "page", 1, 1, 1_000_000)
	size = queryInt(c, "page_size", defaultSize, 1, 200)
	return page, size, (page - 1) * size
}
