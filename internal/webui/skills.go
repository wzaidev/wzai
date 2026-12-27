package webui

// 本文件实现技能（skills）管理路由：
//
//	GET    /api/skills            列出技能（可 q= 检索、category= 过滤）
//	GET    /api/skills/:name      读取单个技能（含正文）
//	POST   /api/skills            创建技能
//	PATCH  /api/skills/:name      更新技能
//	DELETE /api/skills/:name      删除技能
//	POST   /api/skills/:name/toggle  启用/禁用技能
//
// 技能服务是可选依赖（Deps.Skills），未注入时统一返回 503，
// 与 data.go 中 note/emoji 等路由的处理方式一致。

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/skills"
)

// SkillService 是技能服务在 WebUI 侧使用的最小接口（本地声明，避免直接依赖实现）。
//
// *skills.Service 天然满足该接口。
type SkillService interface {
	List(category string) []skills.Entry
	Get(name string) (*skills.Skill, error)
	Search(query string, limit int) []skills.SearchResult
	Create(input skills.CreateInput) (*skills.Skill, error)
	Update(name string, input skills.UpdateInput) (*skills.Skill, error)
	Delete(name string) error
	Toggle(name string, enabled bool) (bool, error)
	Export(name string) ([]byte, error)
}

// registerSkillRoutes 注册技能管理路由。
func registerSkillRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/skills", a.handleSkillList)
	g.POST("/skills", a.handleSkillCreate)
	g.GET("/skills/:name", a.handleSkillGet)
	g.PATCH("/skills/:name", a.handleSkillPatch)
	g.DELETE("/skills/:name", a.handleSkillDelete)
	g.POST("/skills/:name/toggle", a.handleSkillToggle)
}

// skillService 取注入的技能服务（可能为 nil）。
func (a *api) skillService() SkillService { return a.deps.Skills }

// handleSkillList 列出/检索技能。
func (a *api) handleSkillList(c *gin.Context) {
	svc := a.skillService()
	if svc == nil {
		notImplemented503(c, "技能系统")
		return
	}
	if q := strings.TrimSpace(c.Query("q")); q != "" {
		limit := queryInt(c, "limit", 20, 1, 50)
		c.JSON(http.StatusOK, gin.H{"success": true, "hits": svc.Search(q, limit)})
		return
	}
	entries := svc.List(c.Query("category"))
	c.JSON(http.StatusOK, gin.H{"success": true, "total": len(entries), "data": entries})
}

// handleSkillGet 返回单个技能（含正文与使用统计，如已注入完整服务）。
func (a *api) handleSkillGet(c *gin.Context) {
	svc := a.skillService()
	if svc == nil {
		notImplemented503(c, "技能系统")
		return
	}
	skill, err := svc.Get(c.Param("name"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": err.Error()})
		return
	}
	data := gin.H{
		"name":        skill.Name,
		"description": skill.Description,
		"version":     skill.Version,
		"author":      skill.Author,
		"license":     skill.License,
		"category":    skill.Category,
		"platforms":   skill.Platforms,
		"tags":        skill.Tags,
		"requires":    skill.Requires,
		"enabled":     skill.Enabled,
		"dir":         skill.Dir,
		"path":        skill.Path,
		"updated_at":  skill.UpdatedAt.Format("2006-01-02 15:04:05"),
		"body":        skill.Body,
	}
	if full, ok := svc.(interface {
		UsageOf(name string) skills.Usage
	}); ok {
		usage := full.UsageOf(skill.Name)
		data["usage_count"] = usage.Count
		data["last_used"] = stateTimestampForWeb(usage.LastUsed)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": data})
}

// handleSkillCreate 创建技能。
func (a *api) handleSkillCreate(c *gin.Context) {
	svc := a.skillService()
	if svc == nil {
		notImplemented503(c, "技能系统")
		return
	}
	var body struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Body        string   `json:"body"`
		Category    string   `json:"category"`
		Platforms   []string `json:"platforms"`
		Tags        []string `json:"tags"`
		Requires    []string `json:"requires"`
		Author      string   `json:"author"`
		Version     string   `json:"version"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须是 JSON")
		return
	}
	if strings.TrimSpace(body.Name) == "" || strings.TrimSpace(body.Description) == "" {
		jsonError(c, http.StatusBadRequest, "bad_request", "name 与 description 必填")
		return
	}
	skill, err := svc.Create(skills.CreateInput{
		Name:        body.Name,
		Description: body.Description,
		Body:        body.Body,
		Category:    body.Category,
		Platforms:   body.Platforms,
		Tags:        body.Tags,
		Requires:    body.Requires,
		Author:      body.Author,
		Version:     body.Version,
	})
	if err != nil {
		jsonError(c, http.StatusBadRequest, "create_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已创建技能", "data": gin.H{
		"name": skill.Name, "category": skill.Category, "path": skill.Path,
	}})
}

// handleSkillPatch 更新技能（body / description / tags 等可选字段）。
func (a *api) handleSkillPatch(c *gin.Context) {
	svc := a.skillService()
	if svc == nil {
		notImplemented503(c, "技能系统")
		return
	}
	var body struct {
		Description *string   `json:"description"`
		Body        *string   `json:"body"`
		Append      string    `json:"append"`
		Platforms   *[]string `json:"platforms"`
		Tags        *[]string `json:"tags"`
		Requires    *[]string `json:"requires"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须是 JSON")
		return
	}
	input := skills.UpdateInput{
		Description: body.Description,
		Body:        body.Body,
		AppendBody:  body.Append,
		Platforms:   body.Platforms,
		Tags:        body.Tags,
		Requires:    body.Requires,
	}
	if input.Description == nil && input.Body == nil && strings.TrimSpace(input.AppendBody) == "" &&
		input.Platforms == nil && input.Tags == nil && input.Requires == nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "没有可更新的字段")
		return
	}
	skill, err := svc.Update(c.Param("name"), input)
	if err != nil {
		jsonError(c, http.StatusNotFound, "update_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已更新技能", "data": gin.H{
		"name": skill.Name, "category": skill.Category, "path": skill.Path,
	}})
}

// handleSkillDelete 删除技能。
func (a *api) handleSkillDelete(c *gin.Context) {
	svc := a.skillService()
	if svc == nil {
		notImplemented503(c, "技能系统")
		return
	}
	if err := svc.Delete(c.Param("name")); err != nil {
		jsonError(c, http.StatusNotFound, "delete_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已删除技能"})
}

// handleSkillToggle 启用/禁用技能。
func (a *api) handleSkillToggle(c *gin.Context) {
	svc := a.skillService()
	if svc == nil {
		notImplemented503(c, "技能系统")
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Enabled == nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须包含 enabled 布尔字段")
		return
	}
	enabled, err := svc.Toggle(c.Param("name"), *body.Enabled)
	if err != nil {
		jsonError(c, http.StatusNotFound, "toggle_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "enabled": enabled})
}

// stateTimestampForWeb 把使用时间格式化为前端可读形式。
func stateTimestampForWeb(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02 15:04:05")
}
