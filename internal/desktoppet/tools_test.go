// 本文件覆盖待办工具与 pet_message 工具的 Schema 与执行。
package desktoppet

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
)

// fakeRegistry 是 contracts.ToolRegistry 的测试实现。
type fakeRegistry struct {
	tools map[string]contracts.Tool
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{tools: make(map[string]contracts.Tool)}
}

func (r *fakeRegistry) Register(tool contracts.Tool) error {
	r.tools[tool.Name()] = tool
	return nil
}

func (r *fakeRegistry) Unregister(name string) { delete(r.tools, name) }

func (r *fakeRegistry) Get(name string) (contracts.Tool, bool) {
	tool, ok := r.tools[name]
	return tool, ok
}

func (r *fakeRegistry) List() []contracts.Tool {
	out := make([]contracts.Tool, 0, len(r.tools))
	for _, tool := range r.tools {
		out = append(out, tool)
	}
	return out
}

// newTestService 构造临时目录中的桌宠服务。
func newTestService(t *testing.T) *Service {
	t.Helper()
	cfg := config.DefaultDesktopPetConfig()
	cfg.Enabled = true
	return NewWithRoot(cfg, t.TempDir())
}

// TestRegisterToolsSchemas 验证 5 个工具都注册且参数是合法 JSON Schema。
func TestRegisterToolsSchemas(t *testing.T) {
	service := newTestService(t)
	registry := newFakeRegistry()
	require.NoError(t, service.RegisterTools(registry))

	names := []string{"add_todo", "list_todos", "complete_todo", "delete_todo", "pet_message"}
	for _, name := range names {
		tool, ok := registry.Get(name)
		require.True(t, ok, name)
		schema := tool.Parameters()
		require.Equal(t, "object", schema["type"], name)
		require.NotNil(t, schema["properties"], name)
		require.NotEmpty(t, tool.Description(), name)
	}
}

// TestTodoToolsExecution 验证工具的执行链路。
func TestTodoToolsExecution(t *testing.T) {
	service := newTestService(t)
	registry := newFakeRegistry()
	require.NoError(t, service.RegisterTools(registry))
	ctx := context.Background()

	addTool, _ := registry.Get("add_todo")
	raw, err := addTool.Execute(ctx, map[string]any{"text": "买咖啡"})
	require.NoError(t, err)
	payload, ok := raw.(map[string]any)
	require.True(t, ok)
	todo, ok := payload["todo"].(Todo)
	require.True(t, ok)
	require.Equal(t, "买咖啡", todo.Text)

	// 缺少文本应报错。
	_, err = addTool.Execute(ctx, map[string]any{})
	require.Error(t, err)

	listTool, _ := registry.Get("list_todos")
	raw, err = listTool.Execute(ctx, map[string]any{})
	require.NoError(t, err)
	payload, _ = raw.(map[string]any)
	require.EqualValues(t, 1, payload["total"])

	completeTool, _ := registry.Get("complete_todo")
	raw, err = completeTool.Execute(ctx, map[string]any{"id": todo.ID})
	require.NoError(t, err)
	payload, _ = raw.(map[string]any)
	require.Equal(t, true, payload["completed"])

	// 只查未完成时为空。
	raw, err = listTool.Execute(ctx, map[string]any{"include_completed": false})
	require.NoError(t, err)
	payload, _ = raw.(map[string]any)
	require.EqualValues(t, 0, payload["total"])

	deleteTool, _ := registry.Get("delete_todo")
	_, err = deleteTool.Execute(ctx, map[string]any{"id": todo.ID})
	require.NoError(t, err)
	require.Empty(t, service.Todos().List())

	// 重复删除报错。
	_, err = deleteTool.Execute(ctx, map[string]any{"id": todo.ID})
	require.Error(t, err)
	// 缺少 id 报错。
	_, err = deleteTool.Execute(ctx, map[string]any{})
	require.Error(t, err)
}

// TestPetMessageTool 验证 pet_message 写入气泡消息。
func TestPetMessageTool(t *testing.T) {
	service := newTestService(t)
	require.NoError(t, service.Start(context.Background()))
	t.Cleanup(func() { _ = service.Stop(context.Background()) })

	registry := newFakeRegistry()
	require.NoError(t, service.RegisterTools(registry))
	tool, _ := registry.Get("pet_message")

	raw, err := tool.Execute(context.Background(), map[string]any{"text": "我在这里", "mood": "happy"})
	require.NoError(t, err)
	payload, _ := raw.(map[string]any)
	message, ok := payload["message"].(PetMessage)
	require.True(t, ok)
	require.Equal(t, "我在这里", message.Text)

	messages := service.Messages()
	require.Len(t, messages, 1)
	require.Equal(t, "我在这里", messages[0].Text)

	// 空文本报错。
	_, err = tool.Execute(context.Background(), map[string]any{"text": "   "})
	require.Error(t, err)
}

// TestToolsWithoutStore 验证存储不可用时工具报错。
func TestToolsWithoutStore(t *testing.T) {
	service := &Service{}
	registry := newFakeRegistry()
	require.NoError(t, service.RegisterTools(registry))
	tool, _ := registry.Get("list_todos")
	_, err := tool.Execute(context.Background(), map[string]any{})
	require.Error(t, err)
}

// TestRegisterToolsRejectsNilRegistry 验证 nil 注册器被拒绝。
func TestRegisterToolsRejectsNilRegistry(t *testing.T) {
	service := NewWithRoot(config.DefaultDesktopPetConfig(), filepath.Join(t.TempDir(), "pet"))
	require.Error(t, service.RegisterTools(nil))
}
