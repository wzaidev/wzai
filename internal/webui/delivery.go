package webui

// 本文件实现投递账本的查询路由，
// 把「结果不确定、可能已经送达」的投递**变成可见** ✓
// （账本由 service-suite 交付 ✓）。
//
//	GET /api/delivery/ambiguous    列出最近的「结果不确定」投递（?limit= ✓）
//	GET /api/delivery/:id          按投递标识查它的全部尝试记录 ✓
//
// ⚠️ **这条路由回答的是「我们做过什么」，不是「平台收没收到」** ✓ ——
// 平台侧**没有**「按消息 ID 查投递状态」的接口 ✓（`platformio.Driver` 只有 5 个方法 ✓，
// 没有查询 ✓；唯一存在的 `GetReceiptByExternalID` 返回的是「**我们自己记的**回执」✓
// 且有 TTL ✓ ⇒ 超时后连它都查不到 ✓）⇒
// 账本里的 `sent` **只代表我们把消息交出去了** ✓，**不代表用户看到了** ✓。
// ⇒ 响应里必须带上这句说明 ✓ ——
// 否则会把「不确定」误读成「已确认送达」✗✗。

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	sendservice "github.com/maibot/maibot/internal/services/send"
)

// DeliveryLedgerService 是投递账本在 WebUI 侧使用的最小接口（本地声明）。
//
// ⚠️ 这里**必须用本地接口** ✓（与 ApprovalService 同一口径 ✓）——
// 这样 WebUI 不必依赖投递层的实现细节 ✓，测试也能塞桩 ✓。
type DeliveryLedgerService interface {
	// RecentAmbiguous 返回最近的「结果不确定」投递记录（可能已送达 ⇒ 禁止重发 ✓）。
	RecentAmbiguous(limit int) []sendservice.DeliveryLedgerEntry
	// Lookup 返回某个投递标识的全部尝试记录（一次投递调用可能有多次尝试 ✓）。
	Lookup(deliveryID string) []sendservice.DeliveryLedgerEntry
}

// DeliveryResumeService 是「人工触发续传」在 WebUI 侧使用的最小接口。
//
// ⚠️ **只有人点了才会发** ✓ —— 投递失败后系统**绝不自动**续传 ✓
// （否则用户会先看到报错、随后又收到消息 ✗ —— 那比不重试更糟 ✗）。
type DeliveryResumeService interface {
	// ResumableDeliveries 列出待人工续传的投递（**纯读** ✓：列 ≠ 发 ✓）。
	ResumableDeliveries(limit int) []sendservice.PendingResume
	// ResumeDelivery 按投递标识**人工触发**续传（只发剩下的段 ✓）。
	ResumeDelivery(ctx context.Context, deliveryID string) (sendservice.ResumeResult, error)
}

// deliveryNote 是随响应一起返回的口径说明（别让「不确定」被误读成「已送达」✓）。
const deliveryNote = "本账本记录的是**我们**的投递尝试与结果；平台侧没有「按消息 ID 查投递状态」的接口，" +
	"因此 kind=sent 只代表消息已交给平台，不代表用户已看到。kind=failed_ambiguous 表示结果不确定（可能已送达，禁止自动重发）。"

// deliveryResumeNote 是续传相关的口径说明（钉死「不自动重发」这条红线 ✓）。
const deliveryResumeNote = "续传**只由人显式触发**：投递失败后系统**不会自动重发**（否则用户会先看到报错、随后又收到消息）。" +
	"续传只发**还没送达**的那几段（已送达的段一个字节都不重发）；暂存缺失/过期/被淘汰 ⇒ 不可续传（一条都不发）。"

// registerDeliveryRoutes 注册投递账本查询路由 + 人工续传入口。
func registerDeliveryRoutes(g *gin.RouterGroup, a *api) {
	// 静态段路由必须先于通配参数路由注册（/delivery/resumable 不能被
	// /delivery/:id 抢先匹配，否则续传列表会变成按标识查询）。
	g.GET("/delivery/ambiguous", a.handleDeliveryAmbiguous)
	// 人工续传：列表（**纯读** ✓）+ 触发（**只有人点了才会发** ✓）。
	g.GET("/delivery/resumable", a.handleDeliveryResumable)
	g.GET("/delivery/:id", a.handleDeliveryLookup)
	g.POST("/delivery/:id/resume", a.handleDeliveryResume)
}

// deliveryLedger 取注入的投递账本（可能为 nil）。
func (a *api) deliveryLedger() DeliveryLedgerService { return a.deps.Delivery }

// handleDeliveryAmbiguous 列出最近的「结果不确定」投递。
func (a *api) handleDeliveryAmbiguous(c *gin.Context) {
	ledger := a.deliveryLedger()
	if ledger == nil {
		notImplemented503(c, "投递账本")
		return
	}
	limit := queryInt(c, "limit", 50, 1, 500)
	entries := ledger.RecentAmbiguous(limit)
	c.JSON(http.StatusOK, gin.H{
		"entries": entries,
		"total":   len(entries),
		"note":    deliveryNote,
	})
}

// handleDeliveryLookup 按投递标识查全部尝试记录。
func (a *api) handleDeliveryLookup(c *gin.Context) {
	ledger := a.deliveryLedger()
	if ledger == nil {
		notImplemented503(c, "投递账本")
		return
	}
	id := c.Param("id")
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少投递标识"})
		return
	}
	entries := ledger.Lookup(id)
	if len(entries) == 0 {
		c.JSON(http.StatusNotFound, gin.H{
			"error": "没有该投递标识的记录（可能已被账本淘汰 —— 账本有界 ✓）",
			"note":  deliveryNote,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"delivery_id": id,
		"entries":     entries,
		"total":       len(entries),
		"note":        deliveryNote,
	})
}

// handleDeliveryResumable 列出**待人工续传**的投递。
//
// ⚠️ **纯读** ✓：列出来**绝不会**触发任何投递 ✓。
func (a *api) handleDeliveryResumable(c *gin.Context) {
	svc := a.deps.DeliveryResume
	if svc == nil {
		notImplemented503(c, "投递续传")
		return
	}
	limit := queryInt(c, "limit", 50, 1, 500)
	entries := svc.ResumableDeliveries(limit)
	c.JSON(http.StatusOK, gin.H{
		"entries": entries,
		"total":   len(entries),
		"note":    deliveryResumeNote,
	})
}

// handleDeliveryResume **人工触发**续传（只发剩下的段 ✓）。
//
// ⚠️ 这是**唯一**的续传入口 ✓ —— 投递失败后**没有任何自动重发** ✓
// （重试调度器**绝不**接进投递链路 ✓：接进去要么阻塞回复链路 ✗，
// 要么变成「用户先看到报错、随后又收到消息」✗ —— 那比不重试更糟 ✗）。
func (a *api) handleDeliveryResume(c *gin.Context) {
	svc := a.deps.DeliveryResume
	if svc == nil {
		notImplemented503(c, "投递续传")
		return
	}
	id := c.Param("id")
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少投递标识"})
		return
	}
	res, err := svc.ResumeDelivery(c.Request.Context(), id)
	if err != nil {
		// 不可续传（暂存缺失/过期/被淘汰）⇒ 409（状态冲突，不是服务故障）✓。
		c.JSON(http.StatusConflict, gin.H{
			"error":   "resume_failed",
			"message": err.Error(),
			"note":    deliveryResumeNote,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"result": res,
		"note":   deliveryResumeNote,
	})
}
