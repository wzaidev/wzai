package webui

import (
	"net/http"
	"strings"
)

// ---------------------------------------------------------------------------
// Permissions
// ---------------------------------------------------------------------------

// Permissions the webui understands. A group (see users.go) grants a subset;
// "*" grants everything. Route specs reference these by name so the docs,
// the menu tree and the guards can never drift apart.
const (
	PermOverview  = "overview"  // 运行概览 / 机器人状态
	PermPlugins   = "plugins"   // 插件管理（列表、重载、禁用）
	PermConfig    = "config"    // 插件配置读写
	PermCache     = "cache"     // 缓存查看/清理
	PermFiles     = "files"     // 文件管理
	PermLogs      = "logs"      // 日志查看
	PermAdapters  = "adapters"  // 适配器读写（热重载）
	PermAI        = "ai"        // AI 实例与角色绑定
	PermFramework = "framework" // 框架级配置
	PermBus       = "bus"       // 命令/总线/去重诊断
	PermAdmin     = "admin"     // 用户/组/会话管理
)

// PermPublic marks a route that needs no session at all.
const PermPublic = "public"

// AllPerms lists every permission in display order (used by the docs page and
// the group editor so new permissions can't be forgotten by the frontend).
var AllPerms = []string{
	PermOverview, PermPlugins, PermConfig, PermCache, PermFiles, PermLogs,
	PermAdapters, PermAI, PermFramework, PermBus, PermAdmin,
}

// PermLabels maps a permission to a Chinese label for the UI.
var PermLabels = map[string]string{
	PermOverview:  "运行概览",
	PermPlugins:   "插件管理",
	PermConfig:    "配置中心",
	PermCache:     "缓存管理",
	PermFiles:     "文件管理",
	PermLogs:      "日志",
	PermAdapters:  "适配器管理",
	PermAI:        "AI 服务",
	PermFramework: "框架配置",
	PermBus:       "事件总线",
	PermAdmin:     "用户管理",
}

// ---------------------------------------------------------------------------
// Routes
// ---------------------------------------------------------------------------

// Route is one API endpoint. The table below is the single source of truth:
// Handler() registers them, Docs() renders them, and the menu tree consults
// the same permission names.
type Route struct {
	// Pattern is a Go 1.22+ ServeMux pattern: "GET /api/plugins".
	Pattern string
	// Perm gates the route (see Perm* constants); "" = authenticated-only,
	// PermPublic = no session required.
	Perm string
	// Summary is one line of documentation.
	Summary string
	// Handler serves the request; guards already ran.
	Handler http.HandlerFunc
	// Hidden excludes the route from the docs index.
	Hidden bool
	// Stream marks long-lived responses that must not be wrapped with body
	// limits or write timeouts (log tailing).
	Stream bool
}

// splitPattern decomposes "GET /api/x" into (method, path).
// Only the first token may be a method: "GET" is looked up by exclusion so a
// path that legitimately starts with the text of a method is not mistaken.
func splitPattern(p string) (method, path string) {
	p = strings.TrimSpace(p)
	if i := strings.IndexByte(p, ' '); i > 0 && !strings.HasPrefix(p, "/") {
		return strings.ToUpper(p[:i]), strings.TrimPrefix(p[i+1:], " ")
	}
	return "", p
}

func (r Route) Method() string { m, _ := splitPattern(r.Pattern); return m }

func (r Route) Path() string { _, p := splitPattern(r.Pattern); return p }
