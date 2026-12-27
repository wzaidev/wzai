// 本文件对应 Python 版 src/desktop_pet/todo_tools.py：
// 主人聊天通过工具管理同一份桌宠待办。
//
// Go 版按任务要求拆成 add_todo / list_todos / complete_todo / delete_todo
// 四个独立工具，参数使用 JSON Schema 声明。

package desktoppet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/contracts"
)

// registerTodoTools 把待办工具登记到注册器。
func registerTodoTools(reg contracts.ToolRegistry, service *Service) error {
	if reg == nil {
		return errors.New("工具注册器不能为空")
	}
	tools := []contracts.Tool{
		&addTodoTool{service: service},
		&listTodosTool{service: service},
		&completeTodoTool{service: service},
		&deleteTodoTool{service: service},
	}
	for _, tool := range tools {
		if err := reg.Register(tool); err != nil {
			return fmt.Errorf("注册桌宠待办工具 %s 失败: %w", tool.Name(), err)
		}
	}
	return nil
}

// requireStore 返回可用待办存储。
func requireStore(service *Service) (*TodoStore, error) {
	if service == nil || service.store == nil {
		return nil, errors.New("桌宠待办存储不可用")
	}
	return service.store, nil
}

// addTodoTool 新增待办。
type addTodoTool struct{ service *Service }

func (t *addTodoTool) Name() string { return "add_todo" }

func (t *addTodoTool) Description() string {
	return "新增桌宠待办。text 为 1 至 200 字；可选 due_at 使用 RFC3339 时间。"
}

func (t *addTodoTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text":   map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
			"due_at": map[string]any{"type": "string", "description": "可选到期时间，RFC3339 格式"},
		},
		"required":             []string{"text"},
		"additionalProperties": false,
	}
}

func (t *addTodoTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	store, err := requireStore(t.service)
	if err != nil {
		return nil, err
	}
	text, _ := args["text"].(string)
	var due *time.Time
	if raw, ok := args["due_at"].(string); ok && strings.TrimSpace(raw) != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, errors.New("due_at 必须为 RFC3339 时间")
		}
		due = &parsed
	}
	item, err := store.AddWithDue(text, due)
	if err != nil {
		return nil, err
	}
	return map[string]any{"todo": item}, nil
}

// listTodosTool 查询待办。
type listTodosTool struct{ service *Service }

func (t *listTodosTool) Name() string { return "list_todos" }

func (t *listTodosTool) Description() string {
	return "查询桌宠待办列表；include_completed=false 时只返回未完成项。"
}

func (t *listTodosTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"include_completed": map[string]any{"type": "boolean", "default": true},
		},
		"additionalProperties": false,
	}
}

func (t *listTodosTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	store, err := requireStore(t.service)
	if err != nil {
		return nil, err
	}
	includeCompleted := true
	if value, ok := args["include_completed"].(bool); ok {
		includeCompleted = value
	}
	items := store.List()
	if !includeCompleted {
		filtered := make([]Todo, 0, len(items))
		for _, item := range items {
			if !item.Completed {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	return map[string]any{"todos": items, "total": len(items)}, nil
}

// completeTodoTool 完成待办。
type completeTodoTool struct{ service *Service }

func (t *completeTodoTool) Name() string { return "complete_todo" }

func (t *completeTodoTool) Description() string {
	return "把待办标记为完成；完成前请先查询真实 todo_id，不猜 ID。"
}

func (t *completeTodoTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id": map[string]any{"type": "string"},
		},
		"required":             []string{"id"},
		"additionalProperties": false,
	}
}

func (t *completeTodoTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	store, err := requireStore(t.service)
	if err != nil {
		return nil, err
	}
	id, _ := args["id"].(string)
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("请先查询待办并提供 id")
	}
	item, err := store.Complete(id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"todo": item, "completed": true}, nil
}

// deleteTodoTool 删除待办。
type deleteTodoTool struct{ service *Service }

func (t *deleteTodoTool) Name() string { return "delete_todo" }

func (t *deleteTodoTool) Description() string {
	return "删除待办；删除前请先查询真实 todo_id，不猜 ID。"
}

func (t *deleteTodoTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id": map[string]any{"type": "string"},
		},
		"required":             []string{"id"},
		"additionalProperties": false,
	}
}

func (t *deleteTodoTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	store, err := requireStore(t.service)
	if err != nil {
		return nil, err
	}
	id, _ := args["id"].(string)
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("请先查询待办并提供 id")
	}
	if err := store.Delete(id); err != nil {
		return nil, err
	}
	return map[string]any{"deleted": id}, nil
}
