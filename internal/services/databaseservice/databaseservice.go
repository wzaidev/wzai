// Package databaseservice 提供通用的数据库 CRUD 操作。
//
// 对应 Python 版 src/services/database_service.py：
//   - db_save / db_get / db_update / db_delete / db_count
//   - store_tool_info
package databaseservice

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
	"gorm.io/gorm"
)

// 日志器。
var log = logger.Get("database_service")

// identRe 匹配合法的 SQL 标识符（列名，可带表名前缀）。
//
// 这些 CRUD 辅助函数的**值**是用占位符参数化的，但**键**（过滤列名、
// 排序列、用于定位记录的 keyField）是直接拼进 SQL 的。
// 调用方一旦把外部输入当成列名传进来，就是一个 SQL 注入点。
// 所以这里对所有参与拼接的标识符做白名单校验。
var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)

// orderRe 匹配排序子句："列名" 或 "列名 asc" / "列名 desc"。
var orderRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*(\s+(?i:asc|desc))?$`)

// validateIdent 校验标识符（列名）合法性。
func validateIdent(kind, ident string) error {
	if ident == "" {
		return fmt.Errorf("数据库服务：%s 不能为空", kind)
	}
	if !identRe.MatchString(ident) {
		return fmt.Errorf("数据库服务：%s 不是合法的列名: %q", kind, ident)
	}
	return nil
}

// validateOrder 校验排序子句合法性。
//
// 允许逗号分隔的多段，每段是 "列名 [asc|desc]"。
func validateOrder(orderBy string) error {
	if strings.TrimSpace(orderBy) == "" {
		return nil
	}
	for _, part := range strings.Split(orderBy, ",") {
		part = strings.TrimSpace(part)
		if !orderRe.MatchString(part) {
			return fmt.Errorf("数据库服务：排序子句不合法: %q", part)
		}
	}
	return nil
}

// applyFilters 把过滤条件拼到查询上（键先做白名单校验）。
func applyFilters(q *gorm.DB, filters map[string]interface{}) (*gorm.DB, error) {
	for k, v := range filters {
		if err := validateIdent("过滤列名", k); err != nil {
			return nil, err
		}
		q = q.Where(k+" = ?", v)
	}
	return q, nil
}

// DBSave 保存一条记录，对应 Python 版 db_save。
//
// keyField/keyValue 用来定位已有记录：找到就更新（用 data），
// 找不到就按 model 当前的内容创建。
func DBSave(ctx context.Context, model interface{}, data map[string]interface{}, keyField string, keyValue interface{}) error {
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	if keyField != "" && keyValue != nil {
		if err := validateIdent("定位列名", keyField); err != nil {
			return err
		}
		result := gdb.WithContext(ctx).Where(keyField+" = ?", keyValue).First(model)
		if result.Error == nil {
			// 更新。
			return gdb.WithContext(ctx).Model(model).Updates(data).Error
		}
		if !db.IsNotFound(result.Error) {
			return result.Error
		}
	}
	// 创建。
	return gdb.WithContext(ctx).Create(model).Error
}

// DBGet 查询记录，对应 Python 版 db_get。
func DBGet(ctx context.Context, model interface{}, filters map[string]interface{}, limit int, orderBy string) (interface{}, error) {
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	if err := validateOrder(orderBy); err != nil {
		return nil, err
	}
	q := gdb.WithContext(ctx).Model(model)
	q, err = applyFilters(q, filters)
	if err != nil {
		return nil, err
	}
	if orderBy != "" {
		q = q.Order(orderBy)
	}
	if limit > 0 {
		q = q.Limit(limit)
	}
	// 注意：这里原来写的是 `return q.Find(model).Error, nil` ——
	// **两个返回值是反的**：调用方拿到的「结果」其实是个 error，
	// 而 error 位永远是 nil，于是调用方以为查询成功，
	// 真正的问题被静默吞掉。正确的顺序是 (结果, 错误)。
	return model, q.Find(model).Error
}

// DBUpdate 更新记录，对应 Python 版 db_update。
func DBUpdate(ctx context.Context, model interface{}, data map[string]interface{}, filters map[string]interface{}) (int64, error) {
	gdb, err := db.Get()
	if err != nil {
		return 0, err
	}
	q := gdb.WithContext(ctx).Model(model)
	q, err = applyFilters(q, filters)
	if err != nil {
		return 0, err
	}
	result := q.Updates(data)
	return result.RowsAffected, result.Error
}

// DBDelete 删除记录，对应 Python 版 db_delete。
func DBDelete(ctx context.Context, model interface{}, filters map[string]interface{}) (int64, error) {
	gdb, err := db.Get()
	if err != nil {
		return 0, err
	}
	q := gdb.WithContext(ctx).Model(model)
	q, err = applyFilters(q, filters)
	if err != nil {
		return 0, err
	}
	result := q.Delete(model)
	return result.RowsAffected, result.Error
}

// DBCount 统计记录数，对应 Python 版 db_count。
func DBCount(ctx context.Context, model interface{}, filters map[string]interface{}) (int64, error) {
	gdb, err := db.Get()
	if err != nil {
		return 0, err
	}
	q := gdb.WithContext(ctx).Model(model)
	q, err = applyFilters(q, filters)
	if err != nil {
		return 0, err
	}
	var count int64
	return count, q.Count(&count).Error
}

// StoreToolInfo 存储工具调用记录，对应 Python 版 store_tool_info。
func StoreToolInfo(ctx context.Context, sessionID, toolID, toolName, toolReasoning string, toolData map[string]interface{}) error {
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	if toolID == "" {
		toolID = fmt.Sprintf("%d", time.Now().UnixMicro())
	}
	dataJSON := "{}"
	if toolData != nil {
		data, err := json.Marshal(toolData)
		if err != nil {
			// 以前这里吞掉了序列化错误（`_`），结果是把 "{}" 写进库，
			// 丢掉了工具数据却看不出任何异常。
			return fmt.Errorf("序列化工具数据失败: %w", err)
		}
		dataJSON = string(data)
	}
	record := db.ToolRecord{
		ToolID:        toolID,
		Timestamp:     time.Now(),
		SessionID:     sessionID,
		ToolName:      toolName,
		ToolReasoning: &toolReasoning,
		ToolData:      &dataJSON,
	}
	if err := gdb.WithContext(ctx).Create(&record).Error; err != nil {
		log.Errorf("存储工具信息失败: %v", err)
		return err
	}
	return nil
}

// ensure gorm import is used.
var _ = gorm.ErrRecordNotFound
