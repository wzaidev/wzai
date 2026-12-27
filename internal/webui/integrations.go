package webui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/mcp"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
	"github.com/maibot/maibot/internal/services/news"
)

// registerIntegrationRoutes 注册文件、MCP、插件、联网搜索与资讯路由。
func registerIntegrationRoutes(g *gin.RouterGroup, a *api) {
	g.POST("/files/upload", a.handleFileUpload)
	g.GET("/files/:ref/download", a.handleFileDownload)

	g.GET("/mcp", a.handleMCPGet)
	g.POST("/mcp/reload", a.handleMCPReload)
	g.POST("/mcp/test", a.handleMCPTest)

	g.GET("/plugins", a.handlePluginList)
	g.POST("/plugins/:id/enable", a.handlePluginToggle(true))
	g.POST("/plugins/:id/disable", a.handlePluginToggle(false))

	g.GET("/web_search", a.handleWebSearch)
	g.GET("/news", a.handleNews)

	// 模型调度状态：异构模型的健康度、延迟与 auto 路由建议。
	g.GET("/scheduler", a.handleSchedulerStatus)
}

// handleSchedulerStatus 返回模型健康档案与按任务的路由建议。
//
// 前端可用它观察"能力参差不齐的模型"被如何调度：
// 哪个熔断了、哪个延迟高、auto 策略下每个任务会先打给谁。
func (a *api) handleSchedulerStatus(c *gin.Context) {
	task := c.Query("task")
	if task == "" {
		task = "replyer"
	}
	var models []config.ModelInfo
	models = schedulerModels(a.deps.LLM)
	c.JSON(http.StatusOK, gin.H{
		"task":   task,
		"health": llm.DefaultTracker.Snapshot(),
		"route":  json.RawMessage(llm.DefaultTracker.AutoRouteJSON(models, task)),
	})
}

// schedulerModels 返回调度器可用的模型列表。
//
// 只读取一次配置快照：两次调用之间配置可能被热重载替换，
// 第二次返回 nil 会触发空指针解引用。
func schedulerModels(mgr *llm.Manager) []config.ModelInfo {
	if mgr == nil {
		return nil
	}
	cfg := mgr.Config()
	if cfg == nil {
		return nil
	}
	return cfg.Models
}

// ---------------------------------------------------------------------------
// 文件
// ---------------------------------------------------------------------------

// handleFileUpload 接收 multipart 上传并通过 FileService 登记。
func (a *api) handleFileUpload(c *gin.Context) {
	if a.deps.Files == nil {
		notImplemented503(c, "文件服务")
		return
	}
	maxBytes := int64(50 << 20)
	if a.deps.Config != nil {
		if cfg := a.deps.Config.Config(); cfg != nil && cfg.Files.MaxUploadMB > 0 {
			maxBytes = int64(cfg.Files.MaxUploadMB) << 20
		}
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes+1<<20)

	header, err := c.FormFile("file")
	if err != nil {
		header, err = c.FormFile("upload")
	}
	if err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "缺少上传文件字段 file")
		return
	}
	if header.Size > maxBytes {
		jsonError(c, http.StatusRequestEntityTooLarge, "file_too_large",
			"文件超过大小限制 "+strconv.FormatInt(maxBytes>>20, 10)+" MiB")
		return
	}
	f, err := header.Open()
	if err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "读取上传文件失败: "+err.Error())
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		jsonError(c, http.StatusInternalServerError, "read_failed", "读取上传文件失败: "+err.Error())
		return
	}
	if int64(len(data)) > maxBytes {
		jsonError(c, http.StatusRequestEntityTooLarge, "file_too_large", "文件超过大小限制")
		return
	}
	mime := header.Header.Get("Content-Type")
	fileRef, err := a.deps.Files.RegisterBytes(header.Filename, data, mime)
	if err != nil {
		jsonError(c, http.StatusBadRequest, "register_failed", "登记文件失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success":  true,
		"file_ref": fileRef,
		"name":     header.Filename,
		"size":     len(data),
		"mime":     mime,
	})
}

// handleFileDownload 通过 file_ref 下载文件。
func (a *api) handleFileDownload(c *gin.Context) {
	if a.deps.Files == nil {
		notImplemented503(c, "文件服务")
		return
	}
	ref := strings.TrimSpace(c.Param("ref"))
	if ref == "" {
		jsonError(c, http.StatusBadRequest, "bad_request", "缺少文件引用")
		return
	}
	asset, err := a.deps.Files.Stat(ref)
	if err != nil {
		jsonError(c, http.StatusNotFound, "not_found", "文件不存在: "+err.Error())
		return
	}
	if asset == nil {
		// 防御空指针：文件服务返回 (nil, nil) 时不应 panic。
		jsonError(c, http.StatusNotFound, "not_found", "文件不存在")
		return
	}
	reader, err := a.deps.Files.Open(ref)
	if err != nil {
		jsonError(c, http.StatusInternalServerError, "open_failed", "打开文件失败: "+err.Error())
		return
	}
	if reader == nil {
		jsonError(c, http.StatusInternalServerError, "open_failed", "打开文件失败: 文件服务返回空句柄")
		return
	}
	defer func() {
		if err := reader.Close(); err != nil {
			logger.Get("webui").Debugf("关闭文件句柄失败: %v", err)
		}
	}()

	name := asset.Name
	if name == "" {
		name = ref
	}
	mime := asset.MimeType
	if mime == "" {
		mime = "application/octet-stream"
	}
	c.Header("Content-Disposition", "attachment; filename=\""+sanitizeFilename(name)+"\"")
	c.Header("Content-Type", mime)
	if asset.Size > 0 {
		c.Header("Content-Length", strconv.FormatInt(asset.Size, 10))
	}
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, reader); err != nil {
		// 响应已经开始，无法再改状态码；至少记录错误便于排查。
		logger.Get("webui").Warnf("写入文件响应失败: %v", err)
	}
}

// sanitizeFilename 去掉会破坏响应头或泄露路径的字符。
func sanitizeFilename(name string) string {
	// 只保留文件名本身，避免把目录结构写进响应头。
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.ReplaceAll(name, "\"", "_")
	name = strings.ReplaceAll(name, "\r", "_")
	name = strings.ReplaceAll(name, "\n", "_")
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, name)
	if strings.TrimSpace(name) == "" || name == "." || name == ".." {
		return "download"
	}
	return name
}

// ---------------------------------------------------------------------------
// MCP
// ---------------------------------------------------------------------------

// handleMCPGet 返回 MCP 配置与连接状态。
func (a *api) handleMCPGet(c *gin.Context) {
	var cfg config.MCPConfig
	if a.deps.Config != nil {
		if c := a.deps.Config.Config(); c != nil {
			cfg = c.MCP
		}
	}
	resp := gin.H{"config": cfg}
	if a.deps.MCP != nil {
		resp["status"] = a.deps.MCP.GetStatusSnapshot()
	} else {
		resp["status"] = nil
		resp["available"] = false
	}
	c.JSON(http.StatusOK, resp)
}

// handleMCPReload 重新加载 MCP 连接。
func (a *api) handleMCPReload(c *gin.Context) {
	if a.deps.MCP == nil {
		notImplemented503(c, "MCP 服务")
		return
	}
	var cfg config.MCPConfig
	if a.deps.Config != nil {
		if c := a.deps.Config.Config(); c != nil {
			cfg = c.MCP
		}
	}
	if err := a.deps.MCP.Reload(c.Request.Context(), cfg, nil); err != nil {
		jsonError(c, http.StatusInternalServerError, "reload_failed", "重载 MCP 失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "status": a.deps.MCP.GetStatusSnapshot()})
}

// mcpTestRequest 是 MCP 测试连接的请求体。
//
// 两种用法：
//   - {"name": "xxx"}：测试**已保存配置**里叫 xxx 的那台服务器；
//   - {"server": {...}}：测试请求里带来的**草稿配置**（还没保存也能试）。
type mcpTestRequest struct {
	Name   string                      `json:"name"`
	Server *config.MCPServerItemConfig `json:"server"`
}

// handleMCPTest 测试单个 MCP 服务器的连接（运维入口）。
//
// 用一次性连接建立、发现工具后立刻释放，不影响正在运行的共享连接。
// 成功与失败都返回**结构化**结果：result.success / result.error /
// result.protocol_version / result.tools。
func (a *api) handleMCPTest(c *gin.Context) {
	var req mcpTestRequest
	// 请求体可空：为空时按 name 查已保存配置。
	_ = c.ShouldBindJSON(&req)

	var target config.MCPServerItemConfig
	switch {
	case req.Server != nil:
		target = *req.Server
	case strings.TrimSpace(req.Name) != "":
		var cfg config.MCPConfig
		if a.deps.Config != nil {
			if cc := a.deps.Config.Config(); cc != nil {
				cfg = cc.MCP
			}
		}
		found := false
		for _, server := range cfg.Servers {
			if server.Name == strings.TrimSpace(req.Name) {
				target = server
				found = true
				break
			}
		}
		if !found {
			jsonError(c, http.StatusBadRequest, "server_not_found",
				"未找到名为 '"+strings.TrimSpace(req.Name)+"' 的 MCP 服务器配置")
			return
		}
	default:
		jsonError(c, http.StatusBadRequest, "missing_server",
			"请提供要测试的服务器：{\"name\": \"已保存配置里的服务器名\"} 或 {\"server\": {…草稿配置…}}")
		return
	}

	result := mcp.TestConnection(c.Request.Context(), target)
	c.JSON(http.StatusOK, gin.H{"success": true, "result": result})
}

// ---------------------------------------------------------------------------
// 插件
// ---------------------------------------------------------------------------

// pluginView 是插件列表项。
type pluginView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description"`
	Author      string   `json:"author"`
	Path        string   `json:"path"`
	Enabled     bool     `json:"enabled"`
	Status      string   `json:"status"`
	Reason      string   `json:"reason,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
}

// handlePluginList 返回已发现插件及其启用 / 加载状态。
func (a *api) handlePluginList(c *gin.Context) {
	if a.deps.Plugins == nil {
		notImplemented503(c, "插件运行时")
		return
	}
	statuses := a.deps.Plugins.PluginLoadStatuses()
	reasons := a.deps.Plugins.PluginLoadFailureReasons()
	discovered := a.deps.Plugins.DiscoverPlugins(config.ConfigVersion, pluginruntime.MinSDKVersion, false)

	views := make([]pluginView, 0, len(discovered))
	seen := map[string]struct{}{}
	for _, item := range discovered {
		if item.Manifest == nil {
			continue
		}
		m := item.Manifest
		id := m.ID
		if id == "" {
			id = m.Name
		}
		seen[id] = struct{}{}
		views = append(views, pluginView{
			ID:          id,
			Name:        m.Name,
			Version:     m.Version,
			Description: m.Description,
			Author:      m.Author.Name,
			Path:        item.Path,
			Enabled:     a.deps.Plugins.IsPluginEnabled(id),
			Status:      statuses[id],
			Reason:      reasons[id],
			Warnings:    item.Warnings,
		})
	}
	// 已加载但未被 DiscoverPlugins 扫到的插件也列出，避免信息缺失。
	for _, id := range a.deps.Plugins.SortedPluginIDs() {
		if _, ok := seen[id]; ok {
			continue
		}
		views = append(views, pluginView{
			ID:      id,
			Name:    id,
			Enabled: a.deps.Plugins.IsPluginEnabled(id),
			Status:  statuses[id],
			Reason:  reasons[id],
		})
	}
	c.JSON(http.StatusOK, gin.H{"plugins": views, "total": len(views)})
}

// handlePluginToggle 返回启用 / 禁用插件的处理函数。
func (a *api) handlePluginToggle(enable bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if a.deps.Plugins == nil {
			notImplemented503(c, "插件运行时")
			return
		}
		id := strings.TrimSpace(c.Param("id"))
		if id == "" {
			jsonError(c, http.StatusBadRequest, "bad_request", "缺少插件 ID")
			return
		}
		var err error
		if enable {
			err = a.deps.Plugins.EnablePlugin(c.Request.Context(), id)
		} else {
			err = a.deps.Plugins.DisablePlugin(c.Request.Context(), id)
		}
		if err != nil {
			jsonError(c, http.StatusBadRequest, "toggle_failed", "操作插件失败: "+err.Error())
			return
		}
		action := "已禁用"
		if enable {
			action = "已启用"
		}
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"id":      id,
			"enabled": enable,
			"status":  a.deps.Plugins.PluginLoadStatuses()[id],
			"message": action + "插件 " + id,
		})
	}
}

// ---------------------------------------------------------------------------
// 联网搜索与资讯
// ---------------------------------------------------------------------------

// handleWebSearch 调用统一联网搜索服务。
func (a *api) handleWebSearch(c *gin.Context) {
	if a.deps.WebSearch == nil {
		notImplemented503(c, "联网搜索服务")
		return
	}
	query := strings.TrimSpace(c.Query("q"))
	if query == "" {
		jsonError(c, http.StatusBadRequest, "bad_request", "缺少查询参数 q")
		return
	}
	limit := queryInt(c, "limit", 5, 1, 20)
	result, err := a.deps.WebSearch.ExecuteSearch(c.Request.Context(), query, limit)
	if err != nil {
		jsonError(c, http.StatusBadGateway, "search_failed", "联网搜索失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, result)
}

// newsCache 是首页资讯服务的轻量包装（服务内部已带缓存）。
type newsCache struct {
	mu  sync.Mutex
	svc *news.Service
}

// newNewsCache 创建资讯缓存包装。
func newNewsCache() *newsCache {
	return &newsCache{svc: news.NewService("")}
}

// fetch 拉取资讯。
func (n *newsCache) fetch(ctx context.Context, force bool) (*news.NewsResponse, error) {
	n.mu.Lock()
	svc := n.svc
	n.mu.Unlock()
	return svc.Fetch(ctx, force)
}

// handleNews 返回首页资讯。
func (a *api) handleNews(c *gin.Context) {
	force := strings.EqualFold(c.Query("force"), "true") || c.Query("force") == "1"
	resp, err := a.news.fetch(c.Request.Context(), force)
	if err != nil {
		jsonError(c, http.StatusBadGateway, "news_failed", "获取资讯失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, resp)
}
