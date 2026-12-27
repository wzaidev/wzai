package webui

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// registerMemoryRoutes 注册长期记忆管理路由。
//
// 所有接口都依赖 MemoryKernel；未注入时返回 503，而不是伪造数据。
func registerMemoryRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/memory/search", a.handleMemorySearch)
	g.GET("/memory/list", a.handleMemoryList)
	g.GET("/memory/stats", a.handleMemoryStats)
	g.DELETE("/memory/paragraph/:hash", a.handleMemoryDeleteParagraph)
}

// handleMemorySearch 语义检索长期记忆。
func (a *api) handleMemorySearch(c *gin.Context) {
	if a.deps.Memory == nil {
		notImplemented503(c, "长期记忆内核")
		return
	}
	query := strings.TrimSpace(c.Query("q"))
	if query == "" {
		jsonError(c, http.StatusBadRequest, "bad_request", "缺少查询参数 q")
		return
	}
	limit := queryInt(c, "limit", 10, 1, 100)
	opts := map[string]any{}
	if sessionID := strings.TrimSpace(c.Query("session_id")); sessionID != "" {
		opts["session_id"] = sessionID
	}
	hits, err := a.deps.Memory.Search(c.Request.Context(), query, limit, opts)
	if err != nil {
		jsonError(c, http.StatusInternalServerError, "search_failed", "记忆检索失败: "+err.Error())
		return
	}
	items := make([]gin.H, 0, len(hits))
	for _, hit := range hits {
		items = append(items, gin.H{
			"id":         hit.ID,
			"content":    hit.Content,
			"score":      hit.Score,
			"source":     hit.Source,
			"session_id": hit.SessionID,
			"metadata":   hit.Metadata,
		})
	}
	c.JSON(http.StatusOK, gin.H{"query": query, "results": items, "total": len(items)})
}

// handleMemoryList 分页列出记忆段落。
func (a *api) handleMemoryList(c *gin.Context) {
	if a.deps.Memory == nil {
		notImplemented503(c, "长期记忆内核")
		return
	}
	limit := queryInt(c, "limit", 20, 1, 200)
	offset := queryInt(c, "offset", 0, 0, 10_000_000)
	paragraphs, total, err := a.deps.Memory.ListParagraphs(offset, limit)
	if err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "读取记忆段落失败: "+err.Error())
		return
	}
	items := make([]gin.H, 0, len(paragraphs))
	for _, p := range paragraphs {
		items = append(items, gin.H{
			"hash":           p.Hash,
			"content":        p.Content,
			"source":         p.Source,
			"metadata":       p.Metadata,
			"word_count":     p.WordCount,
			"knowledge_type": p.KnowledgeType,
			"created_at":     p.CreatedAt,
			"updated_at":     p.UpdatedAt,
			"event_time":     p.EventTime,
		})
	}
	c.JSON(http.StatusOK, gin.H{
		"paragraphs": items,
		"total":      total,
		"offset":     offset,
		"limit":      limit,
	})
}

// handleMemoryStats 返回记忆内核统计。
func (a *api) handleMemoryStats(c *gin.Context) {
	if a.deps.Memory == nil {
		notImplemented503(c, "长期记忆内核")
		return
	}
	stats, err := a.deps.Memory.Stats(c.Request.Context())
	if err != nil {
		jsonError(c, http.StatusInternalServerError, "stats_failed", "读取记忆统计失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"stats": stats})
}

// handleMemoryDeleteParagraph 删除指定 hash 的记忆段落。
func (a *api) handleMemoryDeleteParagraph(c *gin.Context) {
	if a.deps.Memory == nil {
		notImplemented503(c, "长期记忆内核")
		return
	}
	hash := strings.TrimSpace(c.Param("hash"))
	if hash == "" {
		jsonError(c, http.StatusBadRequest, "bad_request", "缺少段落 hash")
		return
	}
	if err := a.deps.Memory.DeleteParagraph(hash); err != nil {
		jsonError(c, http.StatusInternalServerError, "delete_failed", "删除记忆段落失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "hash": hash, "message": "已删除记忆段落"})
}
