package webui

// 本文件是 WebUI 加固回归测试：覆盖本次修复的鉴权绕过、WebSocket 来源校验、
// 请求体上限、统计计数污染、空指针、错误吞掉等缺陷。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/llm"
)

// ---------------------------------------------------------------------------
// 认证：特权路由必须携带令牌
// ---------------------------------------------------------------------------

// TestPrivilegedAuthRoutesRequireToken 验证令牌更新/重生成路由不再被路径前缀绕过。
func TestPrivilegedAuthRoutesRequireToken(t *testing.T) {
	h := newHarness(t)

	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"更新令牌", http.MethodPost, "/api/auth/update", `{"new_token":"custom-token-123"}`},
		{"重生成令牌", http.MethodPost, "/api/auth/regenerate", `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := doReq(h.router, req)
			require.Equal(t, http.StatusUnauthorized, w.Code, "未携带令牌时不应放行: %s", w.Body.String())
			body := decodeJSON(t, w)
			require.Equal(t, "unauthorized", body["error"])
		})
	}
}

// TestPrivilegedAuthRoutesAcceptValidToken 验证携带有效令牌时特权路由可用。
func TestPrivilegedAuthRoutesAcceptValidToken(t *testing.T) {
	h := newHarness(t)

	// 更新令牌：携带有效令牌时可用。
	w := doReq(h.router, h.authReq(http.MethodPost, "/api/auth/update",
		map[string]any{"new_token": "custom-token-456"}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// 无令牌与旧令牌都被拒绝。
	w = doReq(h.router, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	require.Equal(t, http.StatusUnauthorized, w.Code)
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/health", nil))
	require.Equal(t, http.StatusUnauthorized, w.Code, "更新后旧令牌应当失效")

	// 新令牌生效。
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.Header.Set("Authorization", "Bearer custom-token-456")
	w = doReq(h.router, req)
	require.Equal(t, http.StatusOK, w.Code)

	// 重新生成令牌：新令牌同样可用。
	req = httptest.NewRequest(http.MethodPost, "/api/auth/regenerate", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer custom-token-456")
	req.Header.Set("Content-Type", "application/json")
	w = doReq(h.router, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// TestTokenUpdateReportsPersistenceFailure 验证令牌落盘失败时接口返回错误而不是假成功。
func TestTokenUpdateReportsPersistenceFailure(t *testing.T) {
	dir := t.TempDir()
	// 用一个已存在的目录作为令牌文件路径，写入必然失败。
	tokens := &tokenManager{path: filepath.Join(dir, "blocked")}
	require.NoError(t, os.MkdirAll(tokens.path, 0o755))
	tokens.ensureLoaded()
	tokens.token = "old-token-value"

	err := tokens.Update("brand-new-token")
	require.Error(t, err, "写盘失败时应返回错误")
	require.Contains(t, err.Error(), "写入 WebUI 令牌失败")
	// 写盘失败时内存中的令牌不应被替换。
	assert.Equal(t, "old-token-value", tokens.Token())
}

// TestTokenRegeneratePersistsNewToken 验证重新生成的令牌会落盘并立即生效。
func TestTokenRegeneratePersistsNewToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "webui.json")
	tokens := &tokenManager{path: path}
	tokens.ensureLoaded()
	old := tokens.Token()

	newToken, err := tokens.Regenerate()
	require.NoError(t, err)
	require.NotEmpty(t, newToken)
	require.NotEqual(t, old, newToken)

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var tf tokenFile
	require.NoError(t, json.Unmarshal(raw, &tf))
	require.Equal(t, newToken, tf.AccessToken)
	require.True(t, tokens.Verify(newToken))
}

// ---------------------------------------------------------------------------
// 请求体上限
// ---------------------------------------------------------------------------

// TestRequestBodyLimitRejectsHugeBody 验证超大请求体被拒绝（413）。
func TestRequestBodyLimitRejectsHugeBody(t *testing.T) {
	h := newHarness(t)
	big := strings.Repeat("a", maxJSONBodyBytes+1024)
	req := httptest.NewRequest(http.MethodPost, "/api/config",
		strings.NewReader(`{"path":"bot.nickname","value":"`+big+`"}`))
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "application/json")

	w := doReq(h.router, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
	body := decodeJSON(t, w)
	require.Equal(t, "body_too_large", body["error"])
}

// TestRequestBodyLimitAllowsNormalBody 验证正常大小的请求体不受影响。
func TestRequestBodyLimitAllowsNormalBody(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, h.authReq(http.MethodPatch, "/api/config",
		map[string]any{"path": "bot.nickname", "value": "正常昵称"}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// ---------------------------------------------------------------------------
// WebSocket 来源校验
// ---------------------------------------------------------------------------

// TestWebSocketRejectsCrossOrigin 验证跨站 Origin 的 WebSocket 握手被拒绝。
func TestWebSocketRejectsCrossOrigin(t *testing.T) {
	h := newHarness(t)
	srv := httptest.NewServer(h.router)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/ws/logs"
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	header := http.Header{
		"Authorization": []string{"Bearer " + h.token},
		"Origin":        []string{"http://evil.example.com"},
	}
	conn, resp, err := dialer.Dial(wsURL, header)
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err, "跨站 Origin 应当被拒绝")
	require.NotNil(t, resp)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
}

// TestWebSocketAllowsSameOrigin 验证同源 Origin 的 WebSocket 握手可以成功。
func TestWebSocketAllowsSameOrigin(t *testing.T) {
	h := newHarness(t)
	srv := httptest.NewServer(h.router)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/ws/logs"
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	header := http.Header{
		"Authorization": []string{"Bearer " + h.token},
		"Origin":        []string{srv.URL},
	}
	conn, resp, err := dialer.Dial(wsURL, header)
	require.NoError(t, err, "同源握手应当成功")
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	require.NotNil(t, conn)
	_ = conn.Close()
}

// TestCheckWebSocketOrigin 表格测试来源判定逻辑。
func TestCheckWebSocketOrigin(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		host   string
		want   bool
	}{
		{"无来源头", "", "example.com", true},
		{"同源", "http://example.com", "example.com", true},
		{"同源忽略大小写", "HTTP://EXAMPLE.COM", "example.com", true},
		{"跨站", "http://evil.com", "example.com", false},
		{"非 http 协议", "file:///tmp/x", "example.com", false},
		{"缺少主机", "http://", "example.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/ws/logs", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			require.Equal(t, tc.want, checkWebSocketOrigin(req))
		})
	}
}

// ---------------------------------------------------------------------------
// 表情包统计：不同维度计数互相污染
// ---------------------------------------------------------------------------

// TestEmojiSummaryCountsAreNotPolluted 验证各维度计数互不影响。
func TestEmojiSummaryCountsAreNotPolluted(t *testing.T) {
	h := newHarness(t)
	now := time.Now()
	require.NoError(t, h.gdb.Create(&db.Image{ImageHash: "a", ImageType: db.ImageEmoji, RecordTime: now, IsRegistered: true}).Error)
	require.NoError(t, h.gdb.Create(&db.Image{ImageHash: "b", ImageType: db.ImageEmoji, RecordTime: now, IsBanned: true}).Error)
	require.NoError(t, h.gdb.Create(&db.Image{ImageHash: "c", ImageType: db.ImageEmoji, RecordTime: now, NoFileFlag: true}).Error)
	require.NoError(t, h.gdb.Create(&db.Image{ImageHash: "d", ImageType: db.ImageImage, RecordTime: now}).Error)

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/emoji/stats/summary", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := decodeJSON(t, w)
	require.EqualValues(t, 3, body["total"])
	require.EqualValues(t, 1, body["registered"])
	require.EqualValues(t, 1, body["banned"])
	require.EqualValues(t, 1, body["no_file"])
}

// ---------------------------------------------------------------------------
// 文件下载：空指针与文件名清理
// ---------------------------------------------------------------------------

// stubFileService 是可控的文件服务桩。
type stubFileService struct {
	asset *db.FileAsset
	data  []byte
}

func (s *stubFileService) RegisterBytes(name string, data []byte, mime string) (string, error) {
	return "ref-1", nil
}

func (s *stubFileService) Stat(fileRef string) (*db.FileAsset, error) {
	return s.asset, nil
}

func (s *stubFileService) Open(fileRef string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(s.data))), nil
}

// TestFileDownloadHandlesNilAsset 验证文件服务返回空资产时不会 panic。
func TestFileDownloadHandlesNilAsset(t *testing.T) {
	h := newHarness(t)
	h.api.deps.Files = &stubFileService{asset: nil, data: []byte("x")}

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/files/ref-1/download", nil))
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	body := decodeJSON(t, w)
	require.Equal(t, "not_found", body["error"])
}

// TestFileDownloadSanitizesFilename 验证响应头里的文件名不会包含路径或引号。
func TestFileDownloadSanitizesFilename(t *testing.T) {
	h := newHarness(t)
	h.api.deps.Files = &stubFileService{
		asset: &db.FileAsset{Name: "../../etc/passwd\"evil\r\nX-Injected: 1", MimeType: "text/plain"},
		data:  []byte("hello"),
	}

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/files/ref-1/download", nil))
	require.Equal(t, http.StatusOK, w.Code)
	disposition := w.Header().Get("Content-Disposition")
	require.NotEmpty(t, disposition)
	require.NotContains(t, disposition, "..")
	require.NotContains(t, disposition, "\"evil")
	require.Empty(t, w.Header().Get("X-Injected"))
}

// TestSanitizeFilename 表格测试文件名清理逻辑。
func TestSanitizeFilename(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"普通名称", "report.txt", "report.txt"},
		{"去除目录", filepath.Join("dir", "sub", "a.txt"), "a.txt"},
		{"去除引号", "a\"b.txt", "a_b.txt"},
		{"去除换行", "a\r\nb.txt", "a__b.txt"},
		{"空名回退", "  ", "download"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, sanitizeFilename(tc.in))
		})
	}
}

// ---------------------------------------------------------------------------
// 调度器：空配置不 panic
// ---------------------------------------------------------------------------

// TestSchedulerModelsWithNilConfig 验证空配置时返回空列表而不是 panic。
func TestSchedulerModelsWithNilConfig(t *testing.T) {
	require.Nil(t, schedulerModels(nil))
	require.Nil(t, schedulerModels(llm.NewManager(nil)))
}

// TestSchedulerStatusWithoutLLM 验证未注入 LLM 时调度器接口仍可用。
func TestSchedulerStatusWithoutLLM(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/scheduler", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// ---------------------------------------------------------------------------
// 笔记列表：limit 上限
// ---------------------------------------------------------------------------

// TestNotesListLimitIsBounded 验证 limit 被限制在合理范围内，不会返回无界结果集。
func TestNotesListLimitIsBounded(t *testing.T) {
	h := newHarness(t)
	for i := 0; i < 205; i++ {
		note := db.Note{Content: fmt.Sprintf("笔记-%d", i), Kind: "fact"}
		require.NoError(t, h.gdb.Create(&note).Error)
	}

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/notes?limit=100000", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := decodeJSON(t, w)
	notesList := body["notes"].([]any)
	require.LessOrEqual(t, len(notesList), 200, "limit 应当被限制到 200 条以内")
}

// ---------------------------------------------------------------------------
// 审批门：请求体错误与结果集上限
// ---------------------------------------------------------------------------

// stubApprovalService 是审批门桩。
type stubApprovalService struct {
	pending   []authz.PendingRequest
	permanent []authz.PermanentEntry
	removed   string
}

func (s *stubApprovalService) ListPending() []authz.PendingRequest { return s.pending }

func (s *stubApprovalService) Resolve(id string, approved, remember bool) bool { return true }

func (s *stubApprovalService) ListPermanent() []authz.PermanentEntry { return s.permanent }

func (s *stubApprovalService) AddPermanent(command string) (authz.PermanentEntry, error) {
	return authz.PermanentEntry{Signature: command, Command: command}, nil
}

func (s *stubApprovalService) RemovePermanent(signature string) error {
	s.removed = signature
	return nil
}

func (s *stubApprovalService) AuditSnapshot() []authz.ApprovalAuditEntry { return nil }

// TestApprovalAllowlistRemoveRejectsBadJSON 验证非法请求体会返回 400 而不是被忽略。
func TestApprovalAllowlistRemoveRejectsBadJSON(t *testing.T) {
	h := newHarness(t)
	h.api.deps.Approval = &stubApprovalService{}

	req := httptest.NewRequest(http.MethodDelete, "/api/approval/allowlist", strings.NewReader("{not-json"))
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "application/json")
	w := doReq(h.router, req)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
}

// TestApprovalAllowlistRemoveAcceptsEmptyBody 验证空请求体会返回“缺少 signature”。
func TestApprovalAllowlistRemoveAcceptsEmptyBody(t *testing.T) {
	h := newHarness(t)
	h.api.deps.Approval = &stubApprovalService{}

	req := httptest.NewRequest(http.MethodDelete, "/api/approval/allowlist", nil)
	req.Header.Set("Authorization", "Bearer "+h.token)
	w := doReq(h.router, req)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	body := decodeJSON(t, w)
	require.Contains(t, body["error"], "signature")
}

// TestApprovalPendingLimit 验证待审批列表返回条数受限且总数正确。
func TestApprovalPendingLimit(t *testing.T) {
	h := newHarness(t)
	svc := &stubApprovalService{}
	for i := 0; i < 600; i++ {
		svc.pending = append(svc.pending, authz.PendingRequest{ID: fmt.Sprintf("p-%d", i)})
	}
	h.api.deps.Approval = svc

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/approval/pending?limit=10", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := decodeJSON(t, w)
	require.EqualValues(t, 600, body["total"])
	require.Len(t, body["data"], 10)
}

// ---------------------------------------------------------------------------
// 配置补丁：map 条目与数组下标
// ---------------------------------------------------------------------------

// TestConfigPatchMapEntry 验证 map 类型配置项可以按文档写入（此前必然报“字段不可写”）。
func TestConfigPatchMapEntry(t *testing.T) {
	h := newHarness(t)

	w := doReq(h.router, h.authReq(http.MethodPatch, "/api/config",
		map[string]any{"path": "log.library_log_levels.testlib", "value": "DEBUG"}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	cfg := h.cfgMgr.Config()
	require.Equal(t, "DEBUG", cfg.Log.LibraryLogLevels["testlib"])

	// 已经存在的键同样可以被覆盖。
	w = doReq(h.router, h.authReq(http.MethodPatch, "/api/config",
		map[string]any{"path": "log.library_log_levels.PIL", "value": "INFO"}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "INFO", h.cfgMgr.Config().Log.LibraryLogLevels["PIL"])
}

// TestSplitConfigPathRejectsInvalidIndex 表格测试非法数组下标被拒绝。
func TestSplitConfigPathRejectsInvalidIndex(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"正常下标", "personality.profiles[0].name", false},
		{"缺右括号", "personality.profiles[0.name", true},
		{"非数字", "personality.profiles[abc].name", true},
		{"带尾巴的数字", "personality.profiles[1abc].name", true},
		{"负数", "personality.profiles[-1].name", true},
		{"空路径", "  ", true},
		{"空段", "a..b", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			segments, err := splitConfigPath(tc.path)
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, segments)
				return
			}
			require.NoError(t, err)
			require.Len(t, segments, 3)
			require.Equal(t, 0, segments[1].index)
		})
	}
}

// ---------------------------------------------------------------------------
// 统计概览：数据库错误不再被吞掉
// ---------------------------------------------------------------------------

// TestStatisticsOverviewReturnsCounts 验证概览统计在有数据时返回正确计数。
func TestStatisticsOverviewReturnsCounts(t *testing.T) {
	h := newHarness(t)
	seedChatData(t, h.gdb)

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/statistics/overview", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := decodeJSON(t, w)
	require.EqualValues(t, 2, body["messages"])
	require.EqualValues(t, 1, body["replies"])
	require.EqualValues(t, 2, body["sessions"])
}
