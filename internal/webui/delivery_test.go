package webui

// 投递账本查询端点的测试。
//
// 关注点三条：
//  1. 「结果不确定」的投递**列得出来** ✓ —— 这是这条路由存在的全部理由 ✓
//     （平台侧没有「查投递状态」的接口 ✓ ⇒ 静默丢消息是唯一的坏结果 ✓）；
//  2. 响应里**必须带口径说明** ✓ —— 否则「不确定」会被误读成「已送达」✗；
//  3. 没注入账本 ⇒ 统一 503 ✓（与审批门同一口径 ✓），不 panic ✓。

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
	sendservice "github.com/maibot/maibot/internal/services/send"
)

// stubDeliveryLedger 是投递账本的测试桩。
type stubDeliveryLedger struct {
	ambiguous []sendservice.DeliveryLedgerEntry
	byID      map[string][]sendservice.DeliveryLedgerEntry
}

func (s stubDeliveryLedger) RecentAmbiguous(limit int) []sendservice.DeliveryLedgerEntry {
	if limit > 0 && len(s.ambiguous) > limit {
		return s.ambiguous[:limit]
	}
	return s.ambiguous
}

func (s stubDeliveryLedger) Lookup(deliveryID string) []sendservice.DeliveryLedgerEntry {
	return s.byID[deliveryID]
}

// TestDeliveryAmbiguousEndpointListsUncertainDeliveries 验证：
// 「结果不确定」的投递列得出来，且响应里带**口径说明** ✓。
func TestDeliveryAmbiguousEndpointListsUncertainDeliveries(t *testing.T) {
	h := newHarness(t)

	// 没注入账本 ⇒ 503（不 panic ✓）。
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/delivery/ambiguous", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "未注入账本时应当统一返回 503")

	h.api.deps.Delivery = stubDeliveryLedger{
		ambiguous: []sendservice.DeliveryLedgerEntry{
			{DeliveryID: "d-1", Target: "s1", Kind: contracts.DeliveryFailedAmbiguous,
				Reason: "等待回执超时", Attempt: 1, Segment: 1, Total: 1},
			{DeliveryID: "d-2", Target: "s2", Kind: contracts.DeliveryFailedAmbiguous,
				Reason: "连接中断", Attempt: 2, Segment: 1, Total: 3},
		},
	}

	w = doReq(h.router, h.authReq(http.MethodGet, "/api/delivery/ambiguous", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	resp := decodeJSON(t, w)
	require.Equal(t, float64(2), resp["total"], "应当列出两条结果不确定的投递")

	entries, ok := resp["entries"].([]any)
	require.True(t, ok, "entries 必须是数组")
	require.Len(t, entries, 2)
	first, ok := entries[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "d-1", first["delivery_id"], "条目要带投递标识（人得靠它去查日志）")
	assert.Equal(t, string(contracts.DeliveryFailedAmbiguous), first["kind"])

	// ⚠️ 口径说明**必须**在响应里 ✓ —— 否则「不确定」会被误读成「已送达」✗。
	note, _ := resp["note"].(string)
	require.NotEmpty(t, note, "响应必须带口径说明")
	assert.Contains(t, note, "不代表用户已看到",
		"说明里必须讲清楚 sent 只代表交给了平台")
}

// TestDeliveryLookupEndpointReportsMissingDelivery 验证：
// 按投递标识查得到全部尝试记录；查不到 ⇒ 明确 404 ✓（不是空数组 ✓）。
func TestDeliveryLookupEndpointReportsMissingDelivery(t *testing.T) {
	h := newHarness(t)
	h.api.deps.Delivery = stubDeliveryLedger{
		byID: map[string][]sendservice.DeliveryLedgerEntry{
			"d-1": {
				{DeliveryID: "d-1", Target: "s1", Kind: contracts.DeliverySent, Attempt: 1},
				{DeliveryID: "d-1", Target: "s1", Kind: contracts.DeliveryFailedAmbiguous,
					Reason: "等待回执超时", Attempt: 2},
			},
		},
	}

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/delivery/d-1", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	resp := decodeJSON(t, w)
	assert.Equal(t, "d-1", resp["delivery_id"])
	entries, ok := resp["entries"].([]any)
	require.True(t, ok)
	assert.Len(t, entries, 2, "同一次投递的多次尝试都要列出来")

	// 查不到 ⇒ 明确 404 ✓。
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/delivery/nope", nil))
	require.Equal(t, http.StatusNotFound, w.Code, "查不到时应当明确 404")
	resp = decodeJSON(t, w)
	errorText, _ := resp["error"].(string)
	require.NotEmpty(t, errorText, "404 要给出说明")
	assert.Contains(t, errorText, "淘汰", "要说明账本是有界的（记录可能已被淘汰）")
}
