package webui

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/notes"
	"github.com/maibot/maibot/internal/paths"
)

// registerDataRoutes 注册表情包 / 表达方式 / 黑话 / 人物信息管理路由。
func registerDataRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/emoji", a.handleEmojiList)
	g.GET("/emoji/stats/summary", a.handleEmojiSummary)
	g.GET("/emoji/:id", a.handleEmojiDetail)
	g.DELETE("/emoji/:id", a.handleEmojiDelete)
	g.POST("/emoji/:id/ban", a.handleEmojiBan(true))
	g.POST("/emoji/:id/unban", a.handleEmojiBan(false))
	g.POST("/emoji/:id/register", a.handleEmojiRegister)

	g.GET("/expression", a.handleExpressionList)
	g.PATCH("/expression/:id", a.handleExpressionPatch)
	g.DELETE("/expression/:id", a.handleExpressionDelete)

	g.GET("/jargon", a.handleJargonList)
	g.PATCH("/jargon/:id", a.handleJargonPatch)
	g.DELETE("/jargon/:id", a.handleJargonDelete)

	g.GET("/person", a.handlePersonList)
	g.PATCH("/person/:id", a.handlePersonPatch)

	// 长期笔记（机器人自我备忘录）。
	g.GET("/notes", a.handleNotesList)
	g.POST("/notes", a.handleNoteCreate)
	g.PATCH("/notes/:id", a.handleNotePatch)
	g.DELETE("/notes/:id", a.handleNoteDelete)
}

// ---------------------------------------------------------------------------
// 笔记
// ---------------------------------------------------------------------------

// noteService 从 DB 打开一个笔记服务（笔记表已在 db.AllModels 中迁移）。
func (a *api) noteService() *notes.Service {
	if a.deps.DB == nil {
		return nil
	}
	return notes.New(a.deps.DB)
}

// handleNotesList 列出/检索笔记。
func (a *api) handleNotesList(c *gin.Context) {
	svc := a.noteService()
	if svc == nil {
		notImplemented503(c, "数据库")
		return
	}
	ctx := c.Request.Context()
	var out []db.Note
	var err error
	// limit 统一走 queryInt：既限制返回条数，也避免非法参数导致无界结果集。
	limit := queryInt(c, "limit", 20, 1, 200)
	if q := strings.TrimSpace(c.Query("q")); q != "" {
		out, err = svc.Search(ctx, q, limit)
	} else {
		kind := notes.ParseKind(c.Query("kind"))
		out, err = svc.List(ctx, notes.ListOptions{Kind: kind, SessionID: c.Query("session_id"), Tags: c.Query("tags"), Limit: limit})
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	count, err := svc.Count(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"total": count, "notes": out})
}

// handleNoteCreate 新建笔记。
func (a *api) handleNoteCreate(c *gin.Context) {
	svc := a.noteService()
	if svc == nil {
		notImplemented503(c, "数据库")
		return
	}
	var body struct {
		Content    string `json:"content"`
		Kind       string `json:"kind"`
		Tags       string `json:"tags"`
		Importance int    `json:"importance"`
		SessionID  string `json:"session_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	id, err := svc.Add(c.Request.Context(), notes.ParseKind(body.Kind), body.Content, body.SessionID, body.Tags, body.Importance)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": id})
}

// handleNotePatch 更新笔记。
func (a *api) handleNotePatch(c *gin.Context) {
	svc := a.noteService()
	if svc == nil {
		notImplemented503(c, "数据库")
		return
	}
	id64, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "非法 id"})
		return
	}
	var body struct {
		Content    string `json:"content"`
		Tags       string `json:"tags"`
		Importance int    `json:"importance"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ok, err := svc.Update(c.Request.Context(), uint(id64), body.Content, body.Tags, body.Importance)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "笔记不存在"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"updated": id64})
}

// handleNoteDelete 归档笔记。
func (a *api) handleNoteDelete(c *gin.Context) {
	svc := a.noteService()
	if svc == nil {
		notImplemented503(c, "数据库")
		return
	}
	id64, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "非法 id"})
		return
	}
	ok, err := svc.Delete(c.Request.Context(), uint(id64))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "笔记不存在"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": id64})
}

// emojiView 是表情包列表项（字段与 Python 版 emoji/schemas.py 对齐）。
type emojiView struct {
	ID           uint     `json:"id"`
	FullPath     string   `json:"full_path"`
	Format       string   `json:"format"`
	EmojiHash    string   `json:"emoji_hash"`
	Description  string   `json:"description"`
	QueryCount   int      `json:"query_count"`
	UsageCount   int      `json:"usage_count"`
	IsRegistered bool     `json:"is_registered"`
	IsBanned     bool     `json:"is_banned"`
	Status       string   `json:"status"`
	Emotion      *string  `json:"emotion"`
	RecordTime   float64  `json:"record_time"`
	RegisterTime *float64 `json:"register_time"`
	LastUsedTime *float64 `json:"last_used_time"`
}

// emotionSplitPattern 与 Python 版一致：按逗号、顿号、分号、空白拆分情绪标签。
var emotionSplitPattern = regexp.MustCompile(`[,，、;；\s]+`)

// toEmojiView 转换表情包模型。
func toEmojiView(img db.Image) emojiView {
	status := "unknown"
	switch {
	case img.IsBanned:
		status = "discarded"
	case img.IsRegistered:
		status = "adopted"
	case strings.TrimSpace(img.Description) != "":
		status = "known"
	}
	var emotion *string
	if strings.TrimSpace(img.Description) != "" {
		parts := emotionSplitPattern.Split(strings.TrimSpace(img.Description), -1)
		seen := map[string]struct{}{}
		var list []string
		for _, p := range parts {
			if p = strings.TrimSpace(p); p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			list = append(list, p)
		}
		if len(list) > 0 {
			joined := strings.Join(list, ",")
			emotion = &joined
		}
	}
	format := strings.TrimPrefix(strings.ToLower(filepath.Ext(img.FullPath)), ".")
	if format == "" {
		format = "unknown"
	}
	view := emojiView{
		ID:           img.ID,
		FullPath:     img.FullPath,
		Format:       format,
		EmojiHash:    img.ImageHash,
		Description:  img.Description,
		QueryCount:   img.QueryCount,
		UsageCount:   img.QueryCount,
		IsRegistered: img.IsRegistered,
		IsBanned:     img.IsBanned,
		Status:       status,
		Emotion:      emotion,
	}
	if !img.RecordTime.IsZero() {
		view.RecordTime = float64(img.RecordTime.Unix())
	}
	if img.RegisterTime != nil {
		v := float64(img.RegisterTime.Unix())
		view.RegisterTime = &v
	}
	if img.LastUsedTime != nil {
		v := float64(img.LastUsedTime.Unix())
		view.LastUsedTime = &v
	}
	return view
}

// handleEmojiList 分页返回 image_type='emoji' 的记录。
func (a *api) handleEmojiList(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	page, size, offset := pageParams(c, 50)
	q := gdb.Model(&db.Image{}).Where("image_type = ?", db.ImageEmoji)
	if search := strings.TrimSpace(c.Query("q")); search != "" {
		like := "%" + search + "%"
		q = q.Where("description LIKE ? OR image_hash LIKE ?", like, like)
	}
	switch strings.ToLower(strings.TrimSpace(c.Query("registered"))) {
	case "true", "1":
		q = q.Where("is_registered = ?", true)
	case "false", "0":
		q = q.Where("is_registered = ?", false)
	}
	switch strings.ToLower(strings.TrimSpace(c.Query("banned"))) {
	case "true", "1":
		q = q.Where("is_banned = ?", true)
	case "false", "0":
		q = q.Where("is_banned = ?", false)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计表情包失败: "+err.Error())
		return
	}
	var rows []db.Image
	if err := q.Order("id DESC").Offset(offset).Limit(size).Find(&rows).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "查询表情包失败: "+err.Error())
		return
	}
	data := make([]emojiView, 0, len(rows))
	for _, row := range rows {
		data = append(data, toEmojiView(row))
	}
	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"total":     total,
		"page":      page,
		"page_size": size,
		"data":      data,
	})
}

// handleEmojiDetail 返回单个表情包。
func (a *api) handleEmojiDetail(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	var row db.Image
	if err := gdb.Where("id = ? AND image_type = ?", c.Param("id"), db.ImageEmoji).First(&row).Error; err != nil {
		jsonError(c, http.StatusNotFound, "not_found", "表情包不存在")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": toEmojiView(row)})
}

// handleEmojiSummary 返回表情包统计摘要。
func (a *api) handleEmojiSummary(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	var total, registered, banned, noFile int64
	// 每个维度都从 gdb 重新构造查询：复用同一个链式 *gorm.DB 会把
	// 前一个维度的 Where 条件累加到后续查询，导致计数互相污染。
	if err := gdb.Model(&db.Image{}).Where("image_type = ?", db.ImageEmoji).Count(&total).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计表情包失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.Image{}).Where("image_type = ? AND is_registered = ?", db.ImageEmoji, true).
		Count(&registered).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计已注册表情包失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.Image{}).Where("image_type = ? AND is_banned = ?", db.ImageEmoji, true).
		Count(&banned).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计封禁表情包失败: "+err.Error())
		return
	}
	if err := gdb.Model(&db.Image{}).Where("image_type = ? AND no_file_flag = ?", db.ImageEmoji, true).
		Count(&noFile).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计缺失文件表情包失败: "+err.Error())
		return
	}
	var usage int64
	row := gdb.Model(&db.Image{}).Where("image_type = ?", db.ImageEmoji).
		Select("COALESCE(SUM(query_count),0)").Row()
	if err := row.Scan(&usage); err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计表情包使用量失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success":     true,
		"total":       total,
		"registered":  registered,
		"banned":      banned,
		"no_file":     noFile,
		"usage_count": usage,
	})
}

// handleEmojiDelete 删除表情包记录并尽力删除磁盘文件。
func (a *api) handleEmojiDelete(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	var row db.Image
	if err := gdb.Where("id = ? AND image_type = ?", c.Param("id"), db.ImageEmoji).First(&row).Error; err != nil {
		jsonError(c, http.StatusNotFound, "not_found", "表情包不存在")
		return
	}
	if err := gdb.Delete(&db.Image{}, row.ID).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "delete_failed", "删除表情包失败: "+err.Error())
		return
	}
	removeInstanceFile(row.FullPath)
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已删除表情包"})
}

// handleEmojiBan 返回设置封禁状态的处理函数。
func (a *api) handleEmojiBan(ban bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		gdb, err := a.gdb()
		if err != nil {
			jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
			return
		}
		var row db.Image
		if err := gdb.Where("id = ? AND image_type = ?", c.Param("id"), db.ImageEmoji).First(&row).Error; err != nil {
			jsonError(c, http.StatusNotFound, "not_found", "表情包不存在")
			return
		}
		if err := gdb.Model(&row).Update("is_banned", ban).Error; err != nil {
			jsonError(c, http.StatusInternalServerError, "update_failed", "更新表情包失败: "+err.Error())
			return
		}
		row.IsBanned = ban
		msg := "已解除封禁"
		if ban {
			msg = "已封禁表情包"
		}
		c.JSON(http.StatusOK, gin.H{"success": true, "message": msg, "data": toEmojiView(row)})
	}
}

// handleEmojiRegister 标记表情包为已注册。
func (a *api) handleEmojiRegister(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	var row db.Image
	if err := gdb.Where("id = ? AND image_type = ?", c.Param("id"), db.ImageEmoji).First(&row).Error; err != nil {
		jsonError(c, http.StatusNotFound, "not_found", "表情包不存在")
		return
	}
	now := time.Now()
	if err := gdb.Model(&row).Updates(map[string]any{"is_registered": true, "register_time": now}).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "update_failed", "注册表情包失败: "+err.Error())
		return
	}
	row.IsRegistered = true
	row.RegisterTime = &now
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已注册表情包", "data": toEmojiView(row)})
}

// removeInstanceFile 仅删除实例目录内的文件，避免误删系统文件。
func removeInstanceFile(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return
	}
	root, err := filepath.Abs(paths.InstanceRoot())
	if err != nil {
		return
	}
	if !strings.HasPrefix(abs, root+string(os.PathSeparator)) {
		return
	}
	if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
		logger.Get("webui").Warnf("删除表情包文件失败: %v", err)
	}
}

// ---------------------------------------------------------------------------
// 表达方式
// ---------------------------------------------------------------------------

// handleExpressionList 分页返回表达方式。
func (a *api) handleExpressionList(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	page, size, offset := pageParams(c, 50)
	q := gdb.Model(&db.Expression{})
	if search := strings.TrimSpace(c.Query("q")); search != "" {
		like := "%" + search + "%"
		q = q.Where("situation LIKE ? OR style LIKE ? OR content_list LIKE ?", like, like, like)
	}
	switch strings.ToLower(strings.TrimSpace(c.Query("checked"))) {
	case "true", "1":
		q = q.Where("checked = ?", true)
	case "false", "0":
		q = q.Where("checked = ?", false)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计表达方式失败: "+err.Error())
		return
	}
	var rows []db.Expression
	if err := q.Order("id DESC").Offset(offset).Limit(size).Find(&rows).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "查询表达方式失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"total":     total,
		"page":      page,
		"page_size": size,
		"data":      rows,
	})
}

// handleExpressionPatch 更新表达方式的审核状态。
func (a *api) handleExpressionPatch(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	var req struct {
		Checked    *bool   `json:"checked"`
		ModifiedBy *string `json:"modified_by"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须是 JSON")
		return
	}
	updates := map[string]any{}
	if req.Checked != nil {
		updates["checked"] = *req.Checked
	}
	if req.ModifiedBy != nil {
		updates["modified_by"] = db.ModifiedBy(*req.ModifiedBy)
	}
	if len(updates) == 0 {
		jsonError(c, http.StatusBadRequest, "bad_request", "没有可更新的字段")
		return
	}
	res := gdb.Model(&db.Expression{}).Where("id = ?", c.Param("id")).Updates(updates)
	if res.Error != nil {
		jsonError(c, http.StatusInternalServerError, "update_failed", "更新表达方式失败: "+res.Error.Error())
		return
	}
	if res.RowsAffected == 0 {
		jsonError(c, http.StatusNotFound, "not_found", "表达方式不存在")
		return
	}
	var row db.Expression
	if err := gdb.Where("id = ?", c.Param("id")).First(&row).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "读取表达方式失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": row})
}

// handleExpressionDelete 删除表达方式。
func (a *api) handleExpressionDelete(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	res := gdb.Delete(&db.Expression{}, c.Param("id"))
	if res.Error != nil {
		jsonError(c, http.StatusInternalServerError, "delete_failed", "删除表达方式失败: "+res.Error.Error())
		return
	}
	if res.RowsAffected == 0 {
		jsonError(c, http.StatusNotFound, "not_found", "表达方式不存在")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已删除表达方式"})
}

// ---------------------------------------------------------------------------
// 黑话
// ---------------------------------------------------------------------------

// handleJargonList 分页返回黑话。
func (a *api) handleJargonList(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	page, size, offset := pageParams(c, 50)
	q := gdb.Model(&db.Jargon{})
	if search := strings.TrimSpace(c.Query("q")); search != "" {
		like := "%" + search + "%"
		q = q.Where("content LIKE ? OR meaning LIKE ?", like, like)
	}
	switch strings.ToLower(strings.TrimSpace(c.Query("complete"))) {
	case "true", "1":
		q = q.Where("is_complete = ?", true)
	case "false", "0":
		q = q.Where("is_complete = ?", false)
	}
	switch strings.ToLower(strings.TrimSpace(c.Query("global"))) {
	case "true", "1":
		q = q.Where("is_global = ?", true)
	case "false", "0":
		q = q.Where("is_global = ?", false)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计黑话失败: "+err.Error())
		return
	}
	var rows []db.Jargon
	if err := q.Order("count DESC, id DESC").Offset(offset).Limit(size).Find(&rows).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "查询黑话失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"total":     total,
		"page":      page,
		"page_size": size,
		"data":      rows,
	})
}

// handleJargonPatch 更新黑话的完成 / 全局 / 释义字段。
func (a *api) handleJargonPatch(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	var req struct {
		IsComplete *bool   `json:"is_complete"`
		IsGlobal   *bool   `json:"is_global"`
		Meaning    *string `json:"meaning"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须是 JSON")
		return
	}
	updates := map[string]any{"updated_timestamp": time.Now()}
	if req.IsComplete != nil {
		updates["is_complete"] = *req.IsComplete
	}
	if req.IsGlobal != nil {
		updates["is_global"] = *req.IsGlobal
	}
	if req.Meaning != nil {
		updates["meaning"] = *req.Meaning
	}
	res := gdb.Model(&db.Jargon{}).Where("id = ?", c.Param("id")).Updates(updates)
	if res.Error != nil {
		jsonError(c, http.StatusInternalServerError, "update_failed", "更新黑话失败: "+res.Error.Error())
		return
	}
	if res.RowsAffected == 0 {
		jsonError(c, http.StatusNotFound, "not_found", "黑话不存在")
		return
	}
	var row db.Jargon
	if err := gdb.Where("id = ?", c.Param("id")).First(&row).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "读取黑话失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": row})
}

// handleJargonDelete 删除黑话。
func (a *api) handleJargonDelete(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	res := gdb.Delete(&db.Jargon{}, c.Param("id"))
	if res.Error != nil {
		jsonError(c, http.StatusInternalServerError, "delete_failed", "删除黑话失败: "+res.Error.Error())
		return
	}
	if res.RowsAffected == 0 {
		jsonError(c, http.StatusNotFound, "not_found", "黑话不存在")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已删除黑话"})
}

// ---------------------------------------------------------------------------
// 人物信息
// ---------------------------------------------------------------------------

// handlePersonList 分页返回人物信息。
func (a *api) handlePersonList(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	page, size, offset := pageParams(c, 50)
	q := gdb.Model(&db.PersonInfo{})
	if search := strings.TrimSpace(c.Query("q")); search != "" {
		like := "%" + search + "%"
		q = q.Where("person_name LIKE ? OR user_nickname LIKE ? OR person_id LIKE ? OR user_id LIKE ?",
			like, like, like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "统计人物信息失败: "+err.Error())
		return
	}
	var rows []db.PersonInfo
	if err := q.Order("know_counts DESC, id DESC").Offset(offset).Limit(size).Find(&rows).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "查询人物信息失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"total":     total,
		"page":      page,
		"page_size": size,
		"data":      rows,
	})
}

// handlePersonPatch 更新人物信息。
func (a *api) handlePersonPatch(c *gin.Context) {
	gdb, err := a.gdb()
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, "db_unavailable", "数据库不可用: "+err.Error())
		return
	}
	var req struct {
		PersonName   *string `json:"person_name"`
		IsKnown      *bool   `json:"is_known"`
		MemoryPoints *string `json:"memory_points"`
		NameReason   *string `json:"name_reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须是 JSON")
		return
	}
	updates := map[string]any{}
	if req.PersonName != nil {
		updates["person_name"] = *req.PersonName
	}
	if req.IsKnown != nil {
		updates["is_known"] = *req.IsKnown
	}
	if req.MemoryPoints != nil {
		updates["memory_points"] = *req.MemoryPoints
	}
	if req.NameReason != nil {
		updates["name_reason"] = *req.NameReason
	}
	if len(updates) == 0 {
		jsonError(c, http.StatusBadRequest, "bad_request", "没有可更新的字段")
		return
	}
	res := gdb.Model(&db.PersonInfo{}).Where("id = ?", c.Param("id")).Updates(updates)
	if res.Error != nil {
		jsonError(c, http.StatusInternalServerError, "update_failed", "更新人物信息失败: "+res.Error.Error())
		return
	}
	if res.RowsAffected == 0 {
		jsonError(c, http.StatusNotFound, "not_found", "人物信息不存在")
		return
	}
	var row db.PersonInfo
	if err := gdb.Where("id = ?", c.Param("id")).First(&row).Error; err != nil {
		jsonError(c, http.StatusInternalServerError, "query_failed", "读取人物信息失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": row})
}
