package webui

import (
	"net/http"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
)

// registerSystemRoutes 注册系统信息与重启路由。
func registerSystemRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/system/info", a.handleSystemInfo)
	g.POST("/system/restart", a.handleSystemRestart)
}

// handleSystemInfo 返回版本、Go 版本、运行时长、数据库与实例目录等。
func (a *api) handleSystemInfo(c *gin.Context) {
	host, port := "0.0.0.0", 8010
	webuiEnabled := true
	if a.deps.Config != nil {
		if cfg := a.deps.Config.Config(); cfg != nil {
			webuiEnabled = cfg.WebUI.Enabled
			if cfg.HTTP.Host != "" {
				host = cfg.HTTP.Host
			}
			if cfg.HTTP.Port > 0 {
				port = cfg.HTTP.Port
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"version":          config.ConfigVersion,
		"model_version":    config.ModelConfigVersion,
		"go_version":       runtime.Version(),
		"go_os":            runtime.GOOS,
		"go_arch":          runtime.GOARCH,
		"pid":              os.Getpid(),
		"uptime_seconds":   a.uptime(),
		"started_at":       a.startTime.Format(time.RFC3339),
		"db_path":          db.Path(),
		"instance_dir":     paths.InstanceRoot(),
		"source_root":      paths.SourceRoot(),
		"logs_dir":         paths.Logs(),
		"http_host":        host,
		"http_port":        port,
		"http_addr":        host + ":" + strconv.Itoa(port),
		"webui_enabled":    webuiEnabled,
		"restart_required": a.restart.Load(),
	})
}

// handleSystemRestart 置位重启标志，由外部进程管理器执行实际重启。
func (a *api) handleSystemRestart(c *gin.Context) {
	a.restart.Store(true)
	c.JSON(http.StatusOK, gin.H{
		"success":           true,
		"restart_requested": true,
		"message":           "已请求重启，等待进程管理器执行",
	})
}
