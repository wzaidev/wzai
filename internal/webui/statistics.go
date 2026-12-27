package webui

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/services/statistics"
)

// registerStatisticsRoutes 注册统计相关路由。
func registerStatisticsRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/statistics/overview", a.handleStatisticsOverview)
	g.GET("/statistics/messages", a.handleStatisticsMessages)
	g.GET("/statistics/model", a.handleStatisticsModel)
	g.GET("/statistics/tools", a.handleStatisticsTools)
	g.GET("/statistics/usage", a.handleStatisticsUsage)
}

// statisticsOverview 是概览数据。
type statisticsOverview struct {
	Messages         int64   `json:"messages"`
	Replies          int64   `json:"replies"`
	Sessions         int64   `json:"sessions"`
	ModelRequests    int64   `json:"model_requests"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	TotalCost        float64 `json:"total_cost"`
	AvgResponseTime  float64 `json:"avg_response_time"`
	ToolCalls        int64   `json:"tool_calls"`
	Emojis           int64   `json:"emojis"`
	Expressions      int64   `json:"expressions"`
	Jargons          int64   `json:"jargons"`
	Persons          int64   `json:"persons"`
	UptimeSeconds    float64 `json:"uptime_seconds"`
	StartedAt        string  `json:"started_at"`
	Version          string  `json:"version"`
}

// handleStatisticsOverview 汇总各表计数与运行时长。
func (a *api) handleStatisticsOverview(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	var ov statisticsOverview
	// 每个统计项都独立构造查询并检查错误，避免失败时静默返回 0。
	if err := gdb.Model(&db.Message{}).Count(&ov.Messages).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计消息失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.Message{}).Where("reply_to IS NOT NULL AND reply_to <> ''").Count(&ov.Replies).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计回复失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.ChatSession{}).Count(&ov.Sessions).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计会话失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.ToolRecord{}).Count(&ov.ToolCalls).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计工具调用失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.Image{}).Where("image_type = ?", db.ImageEmoji).Count(&ov.Emojis).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计表情包失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.Expression{}).Count(&ov.Expressions).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计表达方式失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.Jargon{}).Count(&ov.Jargons).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计黑话失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.PersonInfo{}).Count(&ov.Persons).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计人物信息失败: "+err.Error())
		return
	}

	row := gdb.Model(&db.ModelUsage{}).
		Select("COUNT(*), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0), COALESCE(SUM(total_tokens),0), COALESCE(SUM(cost),0), COALESCE(AVG(time_cost),0)").
		Row()
	if err := row.Scan(&ov.ModelRequests, &ov.PromptTokens, &ov.CompletionTokens, &ov.TotalTokens, &ov.TotalCost, &ov.AvgResponseTime); err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计模型用量失败: "+err.Error())
		return
	}
	if ov.TotalTokens == 0 {
		ov.TotalTokens = ov.PromptTokens + ov.CompletionTokens
	}
	ov.UptimeSeconds = a.uptime()
	ov.StartedAt = a.startTime.Format(time.RFC3339)
	ov.Version = config.ConfigVersion
	c.JSON(http.StatusOK, ov)
}

// handleStatisticsUsage 返回费用、token 与缓存命中率的看板数据。
//
// 这是 statistics.GenerateUsageReport 的对外出口：按任务拆分请求数、失败数、
// token 消耗，并给出缓存命中率与「通过缓存省下的钱」。
//
// 查询参数 days：统计窗口（天），默认 30，上限 365。
func (a *api) handleStatisticsUsage(c *gin.Context) {
	days := 30
	if raw := c.Query("days"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 365 {
			days = n
		}
	}
	report, err := statistics.GenerateUsageReport(c.Request.Context(), days)
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "生成用量报告失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, report)
}

// messagePoint 是按天的消息量。
type messagePoint struct {
	Date  string `json:"date"`
	Count int64  `json:"count"`
}

// handleStatisticsMessages 返回最近 N 天按天聚合的消息量。
func (a *api) handleStatisticsMessages(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	days := queryInt(c, "days", 7, 1, 365)
	since := time.Now().AddDate(0, 0, -days).Format("2006-01-02 15:04:05")

	var points []messagePoint
	err = gdb.Model(&db.Message{}).
		Select("date(COALESCE(received_at, timestamp)) AS date, COUNT(*) AS count").
		Where("COALESCE(received_at, timestamp) >= ?", since).
		Group("date(COALESCE(received_at, timestamp))").
		Order("date ASC").
		Scan(&points).Error
	if err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "查询消息统计失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"days": days, "points": points, "total": sumMessagePoints(points)})
}

// sumMessagePoints 汇总消息量。
func sumMessagePoints(points []messagePoint) int64 {
	var total int64
	for _, p := range points {
		total += p.Count
	}
	return total
}

// modelStatPoint 是模型维度的统计。
type modelStatPoint struct {
	ModelName        string  `json:"model_name"`
	ProviderName     string  `json:"provider_name"`
	RequestCount     int64   `json:"request_count"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	Cost             float64 `json:"cost"`
	AvgResponseTime  float64 `json:"avg_response_time"`
}

// handleStatisticsModel 返回最近 N 天的模型调用统计。
func (a *api) handleStatisticsModel(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	days := queryInt(c, "days", 7, 1, 365)
	since := time.Now().AddDate(0, 0, -days)
	var stats []modelStatPoint
	err = gdb.Model(&db.ModelUsage{}).
		Select(`COALESCE(model_assign_name, model_name, 'unknown') AS model_name,
			COALESCE(model_api_provider_name, 'unknown') AS provider_name,
			COUNT(*) AS request_count,
			COALESCE(SUM(prompt_tokens),0) AS prompt_tokens,
			COALESCE(SUM(completion_tokens),0) AS completion_tokens,
			COALESCE(SUM(total_tokens),0) AS total_tokens,
			COALESCE(SUM(cost),0) AS cost,
			COALESCE(AVG(time_cost),0) AS avg_response_time`).
		Where("timestamp >= ?", since).
		Group("model_name, provider_name").
		Order("request_count DESC").
		Scan(&stats).Error
	if err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "查询模型统计失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"days": days, "models": stats})
}

// toolStatPoint 是工具调用统计。
type toolStatPoint struct {
	ToolName     string    `json:"tool_name"`
	CallCount    int64     `json:"call_count"`
	LastCalledAt time.Time `json:"last_called_at"`
}

// handleStatisticsTools 返回工具调用排行。
func (a *api) handleStatisticsTools(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	limit := queryInt(c, "limit", 50, 1, 500)
	var stats []toolStatPoint
	err = gdb.Model(&db.ToolRecord{}).
		Select("COALESCE(tool_name, 'unknown') AS tool_name, COUNT(*) AS call_count, MAX(timestamp) AS last_called_at").
		Group("COALESCE(tool_name, 'unknown')").
		Order("call_count DESC").
		Limit(limit).
		Scan(&stats).Error
	if err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "查询工具统计失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"tools": stats})
}
