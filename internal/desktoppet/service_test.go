// 本文件覆盖 HTTP 接口（页面、状态、待办、消息）与事件 hooks。
package desktoppet

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// newPetTestServer 构造已注册路由的测试服务。
func newPetTestServer(t *testing.T) (*Service, *httptest.Server) {
	t.Helper()
	cfg := config.DefaultDesktopPetConfig()
	cfg.Enabled = true
	service := NewWithRoot(cfg, t.TempDir())
	mux := http.NewServeMux()
	service.RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return service, server
}

// getJSON 发起 GET 并解析 JSON 响应。
func getJSON(t *testing.T, url string, target any) *http.Response {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	if target != nil {
		require.NoError(t, json.NewDecoder(resp.Body).Decode(target))
	}
	return resp
}

// TestPetPageServed 验证内嵌页面。
func TestPetPageServed(t *testing.T) {
	_, server := newPetTestServer(t)
	resp, err := http.Get(server.URL + "/desktop-pet")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "text/html")
	body := readAll(t, resp)
	require.Contains(t, body, "麦麦桌宠")
	require.Contains(t, body, "/desktop-pet/state")
}

// TestPetStateEndpoint 验证状态接口。
func TestPetStateEndpoint(t *testing.T) {
	service, server := newPetTestServer(t)
	require.NoError(t, service.Start(context.Background()))
	t.Cleanup(func() { _ = service.Stop(context.Background()) })

	var state map[string]any
	resp := getJSON(t, server.URL+"/desktop-pet/state", &state)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "application/json")
	require.Equal(t, true, state["enabled"])
	require.Equal(t, true, state["running"])
	require.Equal(t, "default", state["skin_id"])
	require.EqualValues(t, 0, state["todo_count"])

	// 只支持 GET。
	resp2, err := http.Post(server.URL+"/desktop-pet/state", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	resp2.Body.Close()
	require.Equal(t, http.StatusMethodNotAllowed, resp2.StatusCode)
}

// TestPetTodosEndpoints 验证待办的增删改查接口。
func TestPetTodosEndpoints(t *testing.T) {
	service, server := newPetTestServer(t)
	require.NoError(t, service.Start(context.Background()))
	t.Cleanup(func() { _ = service.Stop(context.Background()) })

	// POST 新增。
	body := `{"text": "测试待办"}`
	resp, err := http.Post(server.URL+"/desktop-pet/todos", "application/json", strings.NewReader(body))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var created Todo
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	resp.Body.Close()
	require.Equal(t, "测试待办", created.Text)

	// GET 列表。
	var listResponse struct {
		Todos []Todo `json:"todos"`
		Total int    `json:"total"`
	}
	getJSON(t, server.URL+"/desktop-pet/todos", &listResponse)
	require.Equal(t, 1, listResponse.Total)
	require.Equal(t, created.ID, listResponse.Todos[0].ID)

	// PATCH 完成。
	patchReq, err := http.NewRequest(http.MethodPatch, server.URL+"/desktop-pet/todos",
		strings.NewReader(`{"id": "`+created.ID+`", "completed": true}`))
	require.NoError(t, err)
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := http.DefaultClient.Do(patchReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, patchResp.StatusCode)
	var completed Todo
	require.NoError(t, json.NewDecoder(patchResp.Body).Decode(&completed))
	patchResp.Body.Close()
	require.True(t, completed.Completed)

	// DELETE 删除。
	deleteReq, err := http.NewRequest(http.MethodDelete, server.URL+"/desktop-pet/todos?id="+created.ID, nil)
	require.NoError(t, err)
	deleteResp, err := http.DefaultClient.Do(deleteReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, deleteResp.StatusCode)
	deleteResp.Body.Close()

	// 再次删除报 404。
	deleteReq, _ = http.NewRequest(http.MethodDelete, server.URL+"/desktop-pet/todos?id="+created.ID, nil)
	deleteResp, err = http.DefaultClient.Do(deleteReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, deleteResp.StatusCode)
	deleteResp.Body.Close()

	// 非法文本报 400。
	resp3, err := http.Post(server.URL+"/desktop-pet/todos", "application/json", strings.NewReader(`{"text": ""}`))
	require.NoError(t, err)
	resp3.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp3.StatusCode)
}

// TestPetMessagesEndpoint 验证消息接口。
func TestPetMessagesEndpoint(t *testing.T) {
	service, server := newPetTestServer(t)
	require.NoError(t, service.Start(context.Background()))
	t.Cleanup(func() { _ = service.Stop(context.Background()) })

	resp, err := http.Post(server.URL+"/desktop-pet/messages", "application/json",
		strings.NewReader(`{"text": "你好呀"}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	resp.Body.Close()

	var payload struct {
		Messages []PetMessage `json:"messages"`
	}
	getJSON(t, server.URL+"/desktop-pet/messages", &payload)
	require.Len(t, payload.Messages, 1)
	require.Equal(t, "你好呀", payload.Messages[0].Text)

	// 状态中的 last_message 已更新。
	var state map[string]any
	getJSON(t, server.URL+"/desktop-pet/state", &state)
	require.Equal(t, "你好呀", state["last_message"])
}

// TestPetUnknownPath 验证未知子路径返回 404。
func TestPetUnknownPath(t *testing.T) {
	_, server := newPetTestServer(t)
	resp, err := http.Get(server.URL + "/desktop-pet/unknown")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// TestPetServiceLifecycleEvents 验证启动/停止发布事件。
func TestPetServiceLifecycleEvents(t *testing.T) {
	service := newTestService(t)
	events, cancel := service.Hooks().Subscribe(8)
	defer cancel()

	ctx := context.Background()
	require.NoError(t, service.Start(ctx))
	select {
	case event := <-events:
		require.Equal(t, "ready", event.Name)
	case <-time.After(time.Second):
		t.Fatal("未收到 ready 事件")
	}

	require.NoError(t, service.Stop(ctx))
	select {
	case event := <-events:
		require.Equal(t, "closed", event.Name)
		require.Equal(t, "stopped", event.Payload["reason"])
	case <-time.After(time.Second):
		t.Fatal("未收到 closed 事件")
	}

	// 重复 Start 幂等。
	require.NoError(t, service.Start(ctx))
	require.NoError(t, service.Start(ctx))
}

// TestHookBusEmitAndStatus 验证事件发布与状态快照。
func TestHookBusEmitAndStatus(t *testing.T) {
	bus := NewHookBus()
	events, cancel := bus.Subscribe(4)
	defer cancel()

	bus.Emit(context.Background(), "clicked", map[string]any{"x": 1})
	select {
	case event := <-events:
		require.Equal(t, "clicked", event.Name)
		require.EqualValues(t, 1, event.Payload["x"])
	default:
		t.Fatal("订阅者未收到事件")
	}

	last := bus.LastEvent()
	require.NotNil(t, last)
	require.Equal(t, "clicked", last.Name)

	status := bus.Status()
	require.Equal(t, "clicked", status["last_event"])
	require.EqualValues(t, 1, status["x"])
}

// TestDesktopPetHookSpecs 验证 hook 声明与 Python 版一致。
func TestDesktopPetHookSpecs(t *testing.T) {
	specs := DesktopPetHookSpecs()
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	require.Contains(t, names, "desktop_pet.ready")
	require.Contains(t, names, "desktop_pet.closed")
	require.Contains(t, names, "desktop_pet.clicked")
	require.Contains(t, names, "desktop_pet.drag_started")
	require.Contains(t, names, "desktop_pet.drag_ended")
	require.Contains(t, names, "desktop_pet.visibility_changed")
	require.Contains(t, names, "desktop_pet.skin_changed")
	for _, spec := range specs {
		require.Equal(t, 5000, spec.DefaultTimeout)
		require.True(t, spec.AllowObserve)
		require.False(t, spec.AllowAbort)
	}
}

// TestBuiltinSkin 验证内置皮肤数据。
func TestBuiltinSkin(t *testing.T) {
	skin := BuiltinSkin()
	require.Equal(t, "builtin", skin.ID)
	require.Equal(t, 1, skin.SchemaVersion)
	require.Equal(t, 150, skin.Canvas.Width)
	require.Equal(t, 107, skin.Canvas.Height)
	require.Len(t, skin.States, 4)
	require.Len(t, skin.Events, 4)
	require.Contains(t, skin.Events, "click")
}

// TestAttachmentRequestValidation 验证附件校验。
func TestAttachmentRequestValidation(t *testing.T) {
	request := &AttachmentRequest{Text: "hello"}
	require.NoError(t, request.Validate())

	// 空消息。
	empty := &AttachmentRequest{}
	require.Error(t, empty.Validate())

	// 图片过多。
	tooMany := &AttachmentRequest{Text: "x"}
	for i := 0; i < 5; i++ {
		tooMany.Images = append(tooMany.Images, ImageAttachment{Base64: ""})
	}
	require.Error(t, tooMany.Validate())
}

// readAll 读取响应体。
func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(data)
}
