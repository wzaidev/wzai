package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/memory/store"
)

// testHarness 汇集测试用依赖，便于在每个测试中复用。
type testHarness struct {
	cfgMgr *config.Manager
	gdb    *gorm.DB
	api    *api
	router *gin.Engine
	token  string
}

// newHarness 创建带临时配置 / 数据库的测试环境。
func newHarness(t *testing.T) *testHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	cfgMgr := config.NewManagerWithPaths(
		filepath.Join(dir, "bot_config.toml"),
		filepath.Join(dir, "model_config.toml"),
	)
	_, err := cfgMgr.Load()
	require.NoError(t, err)
	cfg := cfgMgr.Config()
	cfg.WebUI.Enabled = true
	cfg.WebUI.AntiCrawlerMode = "false"
	cfg.HTTP.Port = 0
	require.NoError(t, cfgMgr.Save(cfg))

	gdb, err := db.OpenAt(filepath.Join(dir, "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	deps := Deps{Config: cfgMgr, DB: gdb}
	a := newAPI(deps)
	a.tokens = &tokenManager{path: filepath.Join(dir, "webui.json"), cfgMgr: cfgMgr}
	a.tokens.ensureLoaded()
	r := routerFromAPI(a, testStaticFS{})
	h := &testHarness{cfgMgr: cfgMgr, gdb: gdb, api: a, router: r, token: a.tokens.token}
	return h
}

// testStaticFS 提供最小静态资源（index.html / app.js / style.css）。
type testStaticFS struct{}

// testFile 是内存中的静态文件。
type testFile struct {
	name string
	data string
	pos  int
}

func (f *testFile) Stat() (fs.FileInfo, error) {
	return testFileInfo{name: f.name, size: int64(len(f.data))}, nil
}
func (f *testFile) Read(p []byte) (int, error) {
	if f.pos >= len(f.data) {
		return 0, io.EOF
	}
	n := copy(p, f.data[f.pos:])
	f.pos += n
	return n, nil
}
func (f *testFile) Close() error { return nil }

// testFileInfo 是最小 FileInfo 实现。
type testFileInfo struct {
	name string
	size int64
}

func (i testFileInfo) Name() string       { return i.name }
func (i testFileInfo) Size() int64        { return i.size }
func (i testFileInfo) Mode() fs.FileMode  { return 0o444 }
func (i testFileInfo) ModTime() time.Time { return time.Time{} }
func (i testFileInfo) IsDir() bool        { return false }
func (i testFileInfo) Sys() any           { return nil }

func (testStaticFS) Open(name string) (fs.File, error) {
	content := map[string]string{
		"static/index.html": "<!doctype html><title>test</title>",
		"static/app.js":     "console.log('ok');",
		"static/style.css":  "body{}",
	}
	if data, ok := content[name]; ok {
		return &testFile{name: name, data: data}, nil
	}
	return nil, fmt.Errorf("not found: %s", name)
}

// authReq 构造带认证头的请求。
func (h *testHarness) authReq(method, url string, body any) *http.Request {
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = strings.NewReader(string(data))
	}
	req := httptest.NewRequest(method, url, reader)
	req.Header.Set("Authorization", "Bearer "+h.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// doReq 执行请求并返回响应。
func doReq(r *gin.Engine, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// decodeJSON 解析响应体。
func decodeJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m))
	return m
}

// ---------------------------------------------------------------------------
// 认证中间件
// ---------------------------------------------------------------------------

// TestAuthMiddlewareRequiresToken 未带令牌时 /api/* 返回 401。
func TestAuthMiddlewareRequiresToken(t *testing.T) {
	h := newHarness(t)
	req := httptest.NewRequest(http.MethodGet, "/api/statistics/overview", nil)
	w := doReq(h.router, req)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	body := decodeJSON(t, w)
	require.Equal(t, "unauthorized", body["error"])
}

// TestAuthMiddlewareAllowsWithToken 带令牌时 /api/* 返回 200。
func TestAuthMiddlewareAllowsWithToken(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/statistics/overview", nil))
	require.Equal(t, http.StatusOK, w.Code)
}

// TestAuthStatus 未登录时返回 authenticated=false。
func TestAuthStatus(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
	require.Equal(t, http.StatusOK, w.Code)
	body := decodeJSON(t, w)
	require.False(t, body["authenticated"].(bool))
}

// TestLoginLogout 登录与登出往返。
func TestLoginLogout(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, httptest.NewRequest(http.MethodPost,
		"/api/auth/login", strings.NewReader(`{"token":"`+h.token+`"}`)))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "登录成功")

	w = doReq(h.router, h.authReq(http.MethodPost, "/api/auth/logout", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "登出")
}

// ---------------------------------------------------------------------------
// 配置点号路径补丁
// ---------------------------------------------------------------------------

// TestConfigPatchDottedPath 验证点号路径修改与回读。
func TestConfigPatchDottedPath(t *testing.T) {
	h := newHarness(t)
	newName := "测试wzai"
	w := doReq(h.router, h.authReq(http.MethodPatch, "/api/config",
		map[string]any{"path": "bot.nickname", "value": newName}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	cfg := h.cfgMgr.Config()
	require.Equal(t, newName, cfg.Bot.Nickname)

	// 从磁盘重新读取，验证已落盘。
	m2 := config.NewManagerWithPaths(h.cfgMgr.BotPath(), h.cfgMgr.ModelPath())
	got, err := m2.Load()
	require.NoError(t, err)
	require.Equal(t, newName, got.Bot.Nickname)

	w = doReq(h.router, h.authReq(http.MethodGet, "/api/config?section=bot", nil))
	require.Equal(t, http.StatusOK, w.Code)
	body := decodeJSON(t, w)
	section := body["config"].(map[string]any)
	require.Equal(t, newName, section["nickname"])
}

// TestConfigSchema 返回顶层段列表。
func TestConfigSchema(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/config/schema", nil))
	require.Equal(t, http.StatusOK, w.Code)
	body := decodeJSON(t, w)
	sections := body["sections"].([]any)
	require.NotEmpty(t, sections)
	names := map[string]bool{}
	for _, s := range sections {
		sm := s.(map[string]any)
		names[sm["name"].(string)] = true
	}
	require.True(t, names["bot"])
	require.True(t, names["chat"])
}

// ---------------------------------------------------------------------------
// 聊天会话与消息
// ---------------------------------------------------------------------------

// seedChatData 写入测试会话与消息。
func seedChatData(t *testing.T, gdb *gorm.DB) {
	t.Helper()
	now := time.Now()
	groupName := "测试群"
	nick := "张三"
	sessions := []db.ChatSession{
		{SessionID: "s-group-1", Platform: "qq", CreatedTimestamp: now, GroupID: ptrStr("g1"), GroupName: &groupName},
		{SessionID: "s-private-1", Platform: "qq", CreatedTimestamp: now, UserID: ptrStr("u1"), UserNickname: &nick},
	}
	for _, s := range sessions {
		require.NoError(t, gdb.Create(&s).Error)
	}
	text1 := "你好"
	text2 := "我在"
	msgs := []db.Message{
		{MessageID: "m1", Timestamp: now.Add(-2 * time.Minute), Platform: "qq", UserID: "u1",
			UserNickname: "张三", SessionID: "s-group-1", GroupID: ptrStr("g1"), GroupName: &groupName,
			ProcessedPlainText: &text1},
		{MessageID: "m2", Timestamp: now.Add(-time.Minute), Platform: "qq", UserID: "bot",
			UserNickname: "wzai", SessionID: "s-group-1", GroupID: ptrStr("g1"), GroupName: &groupName,
			ProcessedPlainText: &text2, ReplyTo: ptrStr("m1")},
	}
	for _, m := range msgs {
		require.NoError(t, gdb.Create(&m).Error)
	}
}

// ptrStr 返回字符串指针。
func ptrStr(s string) *string { return &s }

// TestChatSessions 列出会话并显示真实名称。
func TestChatSessions(t *testing.T) {
	h := newHarness(t)
	seedChatData(t, h.gdb)
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/chat/sessions", nil))
	require.Equal(t, http.StatusOK, w.Code)
	body := decodeJSON(t, w)
	sessions := body["sessions"].([]any)
	require.Len(t, sessions, 2)
	first := sessions[0].(map[string]any)
	require.NotEmpty(t, first["name"])
	require.Contains(t, first["name"].(string), "测试群")
}

// TestChatMessages 分页返回会话消息。
func TestChatMessages(t *testing.T) {
	h := newHarness(t)
	seedChatData(t, h.gdb)
	url := "/api/chat/messages?session_id=s-group-1&page=1&page_size=10"
	w := doReq(h.router, h.authReq(http.MethodGet, url, nil))
	require.Equal(t, http.StatusOK, w.Code)
	body := decodeJSON(t, w)
	msgs := body["messages"].([]any)
	require.Len(t, msgs, 2)
	require.Equal(t, "s-group-1", body["session_id"])
	require.EqualValues(t, 2, body["total"])
}

// TestChatSendNoChatSender 未注入 ChatSender 时返回 503。
func TestChatSendNoChatSender(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, h.authReq(http.MethodPost,
		"/api/chat/session/s-private-1/send", map[string]any{"text": "hi"}))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// ---------------------------------------------------------------------------
// 表情包
// ---------------------------------------------------------------------------

// TestEmojiList 返回 image_type=emoji 的记录。
func TestEmojiList(t *testing.T) {
	h := newHarness(t)
	desc := "开心"
	now := time.Now()
	require.NoError(t, h.gdb.Create(&db.Image{
		ImageHash: "h1", Description: desc, FullPath: "/emoji/h1.gif",
		ImageType: db.ImageEmoji, IsRegistered: true, RecordTime: now,
	}).Error)
	require.NoError(t, h.gdb.Create(&db.Image{
		ImageHash: "h2", Description: "普通图片", FullPath: "/img/h2.png",
		ImageType: db.ImageImage, RecordTime: now,
	}).Error)

	w := doReq(h.router, h.authReq(http.MethodGet, "/api/emoji", nil))
	require.Equal(t, http.StatusOK, w.Code)
	body := decodeJSON(t, w)
	data := body["data"].([]any)
	require.Len(t, data, 1)
	first := data[0].(map[string]any)
	require.Equal(t, "h1", first["emoji_hash"])
	require.Equal(t, "adopted", first["status"])
}

// ---------------------------------------------------------------------------
// 统计概览
// ---------------------------------------------------------------------------

// TestStatisticsOverview 汇总计数。
func TestStatisticsOverview(t *testing.T) {
	h := newHarness(t)
	seedChatData(t, h.gdb)
	// Windows 时钟可能与 newHarness 处于同一刻度，合法的 0 uptime 不应造成假红。
	// 固定一个已知起点，直接验证接口报告的运行时长与启动时间。
	startedAt := time.Now().Add(-2 * time.Second)
	h.api.startTime = startedAt
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/statistics/overview", nil))
	require.Equal(t, http.StatusOK, w.Code)
	body := decodeJSON(t, w)
	require.EqualValues(t, 2, body["messages"])
	require.EqualValues(t, 2, body["sessions"])
	require.EqualValues(t, 1, body["replies"])
	require.GreaterOrEqual(t, body["uptime_seconds"].(float64), 2.0)
	require.Equal(t, startedAt.Format(time.RFC3339), body["started_at"])
	require.NotEmpty(t, body["version"])
}

// ---------------------------------------------------------------------------
// WebSocket 日志握手
// ---------------------------------------------------------------------------

// TestLogsWSHandshake 使用 gorilla dialer 验证 WebSocket 升级。
func TestLogsWSHandshake(t *testing.T) {
	h := newHarness(t)
	srv := httptest.NewServer(h.router)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/ws/logs"
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	header := http.Header{"Authorization": []string{"Bearer " + h.token}}
	conn, resp, err := dialer.Dial(wsURL, header)
	require.NoError(t, err, "dial failed")
	if resp != nil {
		defer resp.Body.Close()
	}
	defer conn.Close()

	// 发送一条日志，验证能通过 Subscribe 推到 WebSocket。
	logger.Initialize(logger.Options{ConsoleLevel: logger.LevelDebug, FileLevel: logger.LevelInfo, Color: false})
	t.Cleanup(logger.Shutdown)
	log := logger.Get("test")
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	var got map[string]any
	for i := 0; i < 50; i++ {
		// ⚠️ 订阅是在**处理协程**里注册的，而 dial 返回只说明握手完成 ——
		// 日志发得太早（协程还没跑到 Subscribe）就会**永远收不到推送**。
		// 这就是本用例以前「单独跑通过、满负载跑偶发失败」的原因。
		// 所以每轮补一条日志，直到收到为止（异步订阅的标准测法）。
		log.Info("hello-webui-test")
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			break
		}
		_, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if len(msg) == 0 {
			continue
		}
		var m map[string]any
		if json.Unmarshal(msg, &m) == nil {
			if strings.Contains(fmt.Sprint(m["message"]), "hello-webui-test") {
				got = m
				break
			}
		}
	}
	require.NotNil(t, got, "未收到日志推送")
	require.Equal(t, "test", got["module"])
}

// ---------------------------------------------------------------------------
// 静态回退
// ---------------------------------------------------------------------------

// TestStaticFallback 未知路径回退到 index.html。
func TestStaticFallback(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, httptest.NewRequest(http.MethodGet, "/some/spa/route", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "<title>test</title>")
}

// TestStaticIndex 根路径返回 index.html。
func TestStaticIndex(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "<title>")
}

// TestStaticAppJS 返回 app.js。
func TestStaticAppJS(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, httptest.NewRequest(http.MethodGet, "/static/app.js", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "console.log")
}

// TestAPI404 /api 下未知路由返回 JSON 404。
func TestAPI404(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/nonexistent", nil))
	require.Equal(t, http.StatusNotFound, w.Code)
	body := decodeJSON(t, w)
	require.Equal(t, "not_found", body["error"])
}

// ---------------------------------------------------------------------------
// 记忆接口（未注入时 503）
// ---------------------------------------------------------------------------

// TestMemoryUnavailable 未注入内核时返回 503。
func TestMemoryUnavailable(t *testing.T) {
	h := newHarness(t)
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/memory/stats", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// TestMemoryAvailable 注入伪内核后返回数据。
func TestMemoryAvailable(t *testing.T) {
	h := newHarness(t)
	h.api.deps.Memory = &fakeMemory{}
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/memory/stats", nil))
	require.Equal(t, http.StatusOK, w.Code)
	body := decodeJSON(t, w)
	stats := body["stats"].(map[string]any)
	require.Equal(t, float64(5), stats["paragraphs"])
}

// fakeMemory 是用于测试的记忆内核桩。
type fakeMemory struct{}

func (fakeMemory) Search(ctx context.Context, query string, limit int, opts map[string]any) ([]contracts.MemoryHit, error) {
	return []contracts.MemoryHit{{
		ID: "hit-1", Content: "记忆内容", Score: 0.9, Source: "chat", SessionID: "s1",
	}}, nil
}
func (fakeMemory) Stats(ctx context.Context) (map[string]any, error) {
	return map[string]any{"paragraphs": 5}, nil
}
func (fakeMemory) ListParagraphs(offset, limit int) ([]store.Paragraph, int64, error) {
	return nil, 5, nil
}
func (fakeMemory) DeleteParagraph(hash string) error { return nil }
