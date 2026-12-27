package webui

// 表情包统计摘要的回归测试（data.go handleEmojiSummary）。
//
// 回归点：四个维度（总数 / 已注册 / 已封禁 / 缺文件）之前**复用同一条
// gorm 链式查询**，而 gorm 的链式调用会把 Where 条件**累加**到后续查询里 ——
// 于是「已注册」这一条的统计里还带着上一条的 image_type 条件，
// 「封禁」「缺文件」的计数则被前面的条件污染成 0。
//
// 现在的实现是每个维度都从 gdb 重新构造查询，这个测试把该行为钉住。

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

// TestEmojiSummaryCountsAreIndependent 验证四个维度的计数互不影响。
func TestEmojiSummaryCountsAreIndependent(t *testing.T) {
	h := newHarness(t)
	now := time.Now()
	require.NoError(t, h.gdb.Create(&db.Image{
		ImageHash: "sum-a", ImageType: db.ImageEmoji, RecordTime: now, IsRegistered: true,
	}).Error)
	require.NoError(t, h.gdb.Create(&db.Image{
		ImageHash: "sum-b", ImageType: db.ImageEmoji, RecordTime: now, IsBanned: true,
	}).Error)
	require.NoError(t, h.gdb.Create(&db.Image{
		ImageHash: "sum-c", ImageType: db.ImageEmoji, RecordTime: now, NoFileFlag: true,
	}).Error)
	// 非表情包图片不应计入任何一项。
	require.NoError(t, h.gdb.Create(&db.Image{
		ImageHash: "sum-d", ImageType: db.ImageImage, RecordTime: now,
	}).Error)

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/emoji/stats/summary", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	body := decodeJSON(t, w)
	require.EqualValues(t, 3, body["total"], "只应统计表情包")
	require.EqualValues(t, 1, body["registered"])
	require.EqualValues(t, 1, body["banned"])
	require.EqualValues(t, 1, body["no_file"])
}
