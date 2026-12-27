package databaseservice

// 通用 CRUD 辅助函数的单元测试（databaseservice.go）。
//
// 重点：这些函数的**值**是参数化的，但**列名**（过滤键、排序列、
// 定位列）是直接拼进 SQL 的 —— 调用方一旦把外部输入当列名传进来，
// 就是 SQL 注入点。所以要对参与拼接的标识符做白名单校验。

import (
	"context"
	"math"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

// newTestDB 建立临时数据库。
func newTestDB(t *testing.T) {
	t.Helper()
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "dbsvc.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
}

// fetch 读回一条记录。
func fetch(t *testing.T, rec *db.ToolRecord, query string, args ...any) {
	t.Helper()
	gdb, err := db.Get()
	require.NoError(t, err)
	require.NoError(t, gdb.Where(query, args...).First(rec).Error)
}

// TestDBSaveCreateAndUpdate 验证保存：先创建再更新。
func TestDBSaveCreateAndUpdate(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()

	rec := &db.ToolRecord{ToolID: "t1", SessionID: "s1", ToolName: "search"}
	require.NoError(t, DBSave(ctx, rec, map[string]interface{}{"session_id": "s1"}, "tool_id", "t1"))

	got, err := DBGet(ctx, &db.ToolRecord{}, map[string]interface{}{"tool_id": "t1"}, 10, "")
	require.NoError(t, err)
	fetched, ok := got.(*db.ToolRecord)
	require.True(t, ok, "DBGet 应返回传入的模型")
	assert.Equal(t, "s1", fetched.SessionID)
	assert.Equal(t, "search", fetched.ToolName)
}

// TestDBGetFilters 验证按条件过滤。
func TestDBGetFilters(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	for i, name := range []string{"a", "b", "c"} {
		rec := &db.ToolRecord{ToolID: name, SessionID: "s", ToolName: name}
		require.NoError(t, DBSave(ctx, rec, nil, "", nil))
		_ = i
	}

	var list []db.ToolRecord
	_, err := DBGet(ctx, &list, map[string]interface{}{"session_id": "s"}, 10, "tool_id asc")
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, "a", list[0].ToolID)
	assert.Equal(t, "c", list[2].ToolID)
}

// TestDBGetLimit 验证 limit 生效。
func TestDBGetLimit(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	for _, name := range []string{"a", "b", "c"} {
		require.NoError(t, DBSave(ctx, &db.ToolRecord{ToolID: name, SessionID: "s"}, nil, "", nil))
	}
	var list []db.ToolRecord
	_, err := DBGet(ctx, &list, map[string]interface{}{"session_id": "s"}, 2, "tool_id asc")
	require.NoError(t, err)
	assert.Len(t, list, 2)
}

// TestDBUpdateAndCountAndDelete 验证更新、统计与删除。
func TestDBUpdateAndCountAndDelete(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	for _, name := range []string{"a", "b"} {
		require.NoError(t, DBSave(ctx, &db.ToolRecord{ToolID: name, SessionID: "s"}, nil, "", nil))
	}

	n, err := DBCount(ctx, &db.ToolRecord{}, map[string]interface{}{"session_id": "s"})
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)

	affected, err := DBUpdate(ctx, &db.ToolRecord{}, map[string]interface{}{"tool_name": "x"},
		map[string]interface{}{"tool_id": "a"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), affected)

	deleted, err := DBDelete(ctx, &db.ToolRecord{}, map[string]interface{}{"tool_id": "b"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	n, err = DBCount(ctx, &db.ToolRecord{}, map[string]interface{}{"session_id": "s"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
}

// TestFilterKeyInjectionRejected 验证过滤列名里的注入被拒。
func TestFilterKeyInjectionRejected(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()

	bad := []string{
		"1=1 OR 1",
		"tool_id; DROP TABLE tool_records",
		"tool_id--",
		"tool id",
		"tool_id)",
		"",
	}
	for _, key := range bad {
		_, err := DBGet(ctx, &[]db.ToolRecord{}, map[string]interface{}{key: "x"}, 10, "")
		assert.Error(t, err, "过滤列名 %q 应被拒绝", key)

		_, err = DBUpdate(ctx, &db.ToolRecord{}, map[string]interface{}{"tool_name": "x"},
			map[string]interface{}{key: "x"})
		assert.Error(t, err, "过滤列名 %q 应被拒绝", key)

		_, err = DBDelete(ctx, &db.ToolRecord{}, map[string]interface{}{key: "x"})
		assert.Error(t, err, "过滤列名 %q 应被拒绝", key)

		_, err = DBCount(ctx, &db.ToolRecord{}, map[string]interface{}{key: "x"})
		assert.Error(t, err, "过滤列名 %q 应被拒绝", key)
	}
}

// TestOrderByInjectionRejected 验证排序列里的注入被拒。
func TestOrderByInjectionRejected(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()

	bad := []string{
		"tool_id; DROP TABLE tool_records",
		"(SELECT 1)",
		"tool_id asc, 1=1",
		"tool_id --",
	}
	for _, order := range bad {
		_, err := DBGet(ctx, &[]db.ToolRecord{}, nil, 10, order)
		assert.Error(t, err, "排序列 %q 应被拒绝", order)
	}
}

// TestValidIdentifiersAccepted 验证合法标识符仍然可用。
func TestValidIdentifiersAccepted(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	require.NoError(t, DBSave(ctx, &db.ToolRecord{ToolID: "t", SessionID: "s"}, nil, "", nil))

	_, err := DBGet(ctx, &[]db.ToolRecord{}, map[string]interface{}{"tool_id": "t"}, 10, "tool_id desc")
	assert.NoError(t, err)
	_, err = DBGet(ctx, &[]db.ToolRecord{}, nil, 10, "tool_id asc, session_id desc")
	assert.NoError(t, err)
}

// TestDBSaveKeyFieldInjectionRejected 验证定位列名里的注入被拒。
func TestDBSaveKeyFieldInjectionRejected(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	err := DBSave(ctx, &db.ToolRecord{}, nil, "tool_id; DROP TABLE tool_records", "t")
	assert.Error(t, err)
}

// TestStoreToolInfo 验证工具调用记录能落库。
func TestStoreToolInfo(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	require.NoError(t, StoreToolInfo(ctx, "s1", "tid", "search", "因为要查资料",
		map[string]interface{}{"q": "猫", "n": 3}))

	var rec db.ToolRecord
	fetch(t, &rec, "tool_id = ?", "tid")
	assert.Equal(t, "s1", rec.SessionID)
	assert.Equal(t, "search", rec.ToolName)
	require.NotNil(t, rec.ToolData)
	assert.Contains(t, *rec.ToolData, "猫")
}

// TestStoreToolInfoGeneratesToolID 验证未给 tool_id 时自动生成。
func TestStoreToolInfoGeneratesToolID(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	require.NoError(t, StoreToolInfo(ctx, "s1", "", "search", "r", nil))

	var rec db.ToolRecord
	fetch(t, &rec, "session_id = ?", "s1")
	assert.NotEmpty(t, rec.ToolID)
}

// TestStoreToolInfoMarshalError 验证序列化失败会报错而不是被吞掉。
//
// 以前这里是 `data, _ := json.Marshal(toolData)` —— 序列化失败（比如 NaN）
// 会被静默吞掉，库里写进 "{}"，工具数据整个丢掉却看不出任何异常。
func TestStoreToolInfoMarshalError(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	err := StoreToolInfo(ctx, "s1", "tid", "search", "r", map[string]interface{}{
		"bad": math.NaN(),
	})
	assert.Error(t, err, "序列化失败必须报错")
}
