package webui

// 本文件实现命令审批门（approval gate）的管理路由，
// 对应 Hermes Agent 的 gateway 审批往返 / WebUI 审批页：
//
//	GET    /api/approval/pending             列出待人工审批的命令
//	POST   /api/approval/:id/resolve         批准/拒绝（body: {approved, remember}）
//	GET    /api/approval/allowlist           列出永久允许条目
//	POST   /api/approval/allowlist           新增永久允许（body: {command}）
//	DELETE /api/approval/allowlist           移除永久允许（?signature= 或 body.signature）
//	GET    /api/approval/audit               审批审计快照
//
// 审批门是可选依赖（Deps.Approval），未注入时统一返回 503。

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/authz"
)

// ApprovalService 是审批门在 WebUI 侧使用的最小接口（本地声明）。
// *authz.Gate 天然满足该接口。
type ApprovalService interface {
	ListPending() []authz.PendingRequest
	Resolve(id string, approved, remember bool) bool
	ListPermanent() []authz.PermanentEntry
	AddPermanent(command string) (authz.PermanentEntry, error)
	RemovePermanent(signature string) error
	AuditSnapshot() []authz.ApprovalAuditEntry
}

// registerApprovalRoutes 注册审批门管理路由。
func registerApprovalRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/approval/pending", a.handleApprovalPending)
	g.POST("/approval/:id/resolve", a.handleApprovalResolve)
	g.GET("/approval/allowlist", a.handleApprovalAllowlist)
	g.POST("/approval/allowlist", a.handleApprovalAllowlistAdd)
	g.DELETE("/approval/allowlist", a.handleApprovalAllowlistRemove)
	g.GET("/approval/audit", a.handleApprovalAudit)
}

// approvalService 取注入的审批门（可能为 nil）。
func (a *api) approvalService() ApprovalService { return a.deps.Approval }

// handleApprovalPending 列出待审批请求。
func (a *api) handleApprovalPending(c *gin.Context) {
	svc := a.approvalService()
	if svc == nil {
		notImplemented503(c, "命令审批门")
		return
	}
	pending := svc.ListPending()
	total := len(pending)
	// 限制单次返回条数，避免待审批队列异常膨胀时响应无界。
	limit := queryInt(c, "limit", 200, 1, 500)
	if len(pending) > limit {
		pending = pending[:limit]
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "total": total, "data": pending})
}

// handleApprovalResolve 批准或拒绝一条请求。
func (a *api) handleApprovalResolve(c *gin.Context) {
	svc := a.approvalService()
	if svc == nil {
		notImplemented503(c, "命令审批门")
		return
	}
	var body struct {
		Approved bool `json:"approved"`
		Remember bool `json:"remember"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "请求体格式错误: " + err.Error()})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "缺少审批请求 ID"})
		return
	}
	if !svc.Resolve(id, body.Approved, body.Remember) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "审批请求不存在或已处理"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "approved": body.Approved, "remember": body.Remember})
}

// handleApprovalAllowlist 列出永久允许条目。
func (a *api) handleApprovalAllowlist(c *gin.Context) {
	svc := a.approvalService()
	if svc == nil {
		notImplemented503(c, "命令审批门")
		return
	}
	entries := svc.ListPermanent()
	total := len(entries)
	limit := queryInt(c, "limit", 200, 1, 500)
	if len(entries) > limit {
		entries = entries[:limit]
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "total": total, "data": entries})
}

// handleApprovalAllowlistAdd 新增永久允许条目。
func (a *api) handleApprovalAllowlistAdd(c *gin.Context) {
	svc := a.approvalService()
	if svc == nil {
		notImplemented503(c, "命令审批门")
		return
	}
	var body struct {
		Command string `json:"command"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "请求体格式错误: " + err.Error()})
		return
	}
	if strings.TrimSpace(body.Command) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "command 不能为空"})
		return
	}
	entry, err := svc.AddPermanent(body.Command)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": entry})
}

// handleApprovalAllowlistRemove 移除永久允许条目。
func (a *api) handleApprovalAllowlistRemove(c *gin.Context) {
	svc := a.approvalService()
	if svc == nil {
		notImplemented503(c, "命令审批门")
		return
	}
	signature := strings.TrimSpace(c.Query("signature"))
	if signature == "" {
		var body struct {
			Signature string `json:"signature"`
		}
		if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
			// 请求体存在但不是合法 JSON 时直接报错，避免静默忽略。
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "请求体格式错误: " + err.Error()})
			return
		}
		signature = strings.TrimSpace(body.Signature)
	}
	if signature == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "缺少 signature"})
		return
	}
	if err := svc.RemovePermanent(signature); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// handleApprovalAudit 返回审批审计快照（最近 N 条）。
func (a *api) handleApprovalAudit(c *gin.Context) {
	svc := a.approvalService()
	if svc == nil {
		notImplemented503(c, "命令审批门")
		return
	}
	limit := queryInt(c, "limit", 100, 1, 500)
	entries := svc.AuditSnapshot()
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "total": len(entries), "data": entries})
}
