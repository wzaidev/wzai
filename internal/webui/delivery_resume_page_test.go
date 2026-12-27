package webui

// 投递续传（人工触发）的 WebUI 入口测试。
//
// 背景：后端已实现 GET /api/delivery/resumable 与 POST /api/delivery/:id/resume
// （只由人显式触发，只补发尚未送达的剩余分段），但页面上一直没有入口，
// 且这两个端点此前没有任何测试。
//
// 两条用例：
//   1. 两个端点能正确路由并返回结构化结果/口径说明（含未注入服务 503）；
//   2. 页面有「待人工续传」表格与按钮，点击调用 POST .../resume，且口径说明可见。

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
	sendservice "github.com/maibot/maibot/internal/services/send"
)

// stubDeliveryResume 是人工续传服务的测试桩。
type stubDeliveryResume struct {
	entries []sendservice.PendingResume
	called  []string
	result  sendservice.ResumeResult
	err     error
}

func (s *stubDeliveryResume) ResumableDeliveries(limit int) []sendservice.PendingResume {
	if limit > 0 && len(s.entries) > limit {
		return s.entries[:limit]
	}
	return s.entries
}

func (s *stubDeliveryResume) ResumeDelivery(_ context.Context, deliveryID string) (sendservice.ResumeResult, error) {
	s.called = append(s.called, deliveryID)
	if s.err != nil {
		return sendservice.ResumeResult{}, s.err
	}
	return s.result, nil
}

// TestDeliveryResumeEndpoints 验证续传列表/触发端点的路由与响应口径。
func TestDeliveryResumeEndpoints(t *testing.T) {
	h := newHarness(t)

	// 未注入服务 ⇒ 统一 503（不 panic）。
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/delivery/resumable", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/delivery/d-1/resume", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	svc := &stubDeliveryResume{
		entries: []sendservice.PendingResume{
			{DeliveryID: "d-1", SessionID: "s1", Delivered: 1, Total: 3,
				Kind: contracts.DeliveryFailedAmbiguous, Reason: "部分投递"},
		},
		result: sendservice.ResumeResult{
			DeliveryID: "d-1-resumed", SessionID: "s1", ResumedSegments: 2,
			MessageIDs: []string{"m2", "m3"},
		},
	}
	h.api.deps.DeliveryResume = svc

	// ① 列表是纯读：列出来不等于发出去。
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/delivery/resumable", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	resp := decodeJSON(t, w)
	entries, ok := resp["entries"].([]any)
	require.True(t, ok)
	require.Len(t, entries, 1)
	first, _ := entries[0].(map[string]any)
	assert.Equal(t, "d-1", first["delivery_id"])
	assert.Equal(t, float64(1), first["delivered"])
	assert.Equal(t, float64(3), first["total"])
	note, _ := resp["note"].(string)
	assert.Contains(t, note, "只由人显式触发", "列表响应必须带不自动重发的口径说明")
	assert.Empty(t, svc.called, "GET 列表绝不能触发续传")

	// ② 人工触发续传：只按标识调用，并返回结果。
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/delivery/d-1/resume", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	resp = decodeJSON(t, w)
	result, ok := resp["result"].(map[string]any)
	require.True(t, ok, "响应必须带 result")
	assert.Equal(t, "d-1-resumed", result["delivery_id"])
	assert.Equal(t, float64(2), result["resumed_segments"])
	require.Equal(t, []string{"d-1"}, svc.called)

	// ③ 不可续传（暂存缺失/过期等）⇒ 409 状态冲突，不是 500。
	svc.err = errors.New("不可续传：暂存已过期")
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/delivery/d-1/resume", nil))
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
}

// TestDeliveryResumePageWiresManualTrigger 验证前端页面真的有「待续传」列表与
// 人工触发按钮，且绝不自动调用续传端点。
func TestDeliveryResumePageWiresManualTrigger(t *testing.T) {
	html := readStatic(t, "index.html")
	js := readStatic(t, "app.js")

	assertHas(t, html, `id="delivery-resumable-table"`, "必须有待人工续传表格")
	assertHas(t, html, `id="delivery-resumable-refresh"`, "必须有刷新待续传按钮")
	assertHas(t, html, `id="delivery-resume-note"`, "必须有续传口径说明元素")

	load := jsFunction(t, js, "loadResumable")
	assertHas(t, load, "/api/delivery/resumable", "列表必须读取待续传端点")
	assertHas(t, load, "data-resume", "每条待续传记录必须渲染续传按钮")
	assertHas(t, load, "resumeDelivery", "按钮点击必须触发续传函数")

	resume := jsFunction(t, js, "resumeDelivery")
	assertHas(t, resume, "'POST'", "续传必须走 POST")
	assertHas(t, resume, "/resume", "必须调用 .../:id/resume 端点")
	assertHas(t, resume, "window.confirm", "人工触发前必须二次确认（绝不静默重发）")

	bind := jsFunction(t, js, "bindEvents")
	assertHas(t, bind, "el('delivery-resumable-refresh').addEventListener('click', loadResumable)",
		"刷新按钮必须接线")
	assertHas(t, bind, "el('delivery-resume-note').textContent = DELIVERY_RESUME_NOTE_FALLBACK",
		"口径说明必须直接显示在页面上")

	note := jsConst(t, js, "DELIVERY_RESUME_NOTE_FALLBACK")
	assertHas(t, note, "只由人显式触发", "兜底口径必须说明人工触发")
	assertHas(t, note, "不会自动重发", "兜底口径必须说明不自动重发")
	assertHas(t, note, "剩余分段", "兜底口径必须说明只补发剩余分段")

	// 非人工路径不得出现自动续传调用（只允许 resumeDelivery 里有 POST .../resume）。
	assert.Equal(t, 1, countOccurrences(js, "/resume'"),
		"POST .../resume 只应出现在人工触发的 resumeDelivery 里")
}

func countOccurrences(s, sub string) int {
	n := 0
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			n++
		}
	}
	return n
}
