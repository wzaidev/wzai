// 本文件对应 Python 版 src/desktop_pet/chat_tools.py 中与桌宠直接相关的部分。
//
// Python 版还提供 list_chat_sessions / handoff_to_chat；这两个工具依赖聊天流
// 目录与心流运行时，不在本包范围内。这里实现 pet_message：让桌宠显示气泡。

package desktoppet

import (
	"context"
	"errors"
	"fmt"

	"github.com/maibot/maibot/internal/contracts"
)

// registerChatTools 把桌宠聊天工具登记到注册器。
func registerChatTools(reg contracts.ToolRegistry, service *Service) error {
	if reg == nil {
		return errors.New("工具注册器不能为空")
	}
	tool := &petMessageTool{service: service}
	if err := reg.Register(tool); err != nil {
		return fmt.Errorf("注册桌宠工具 %s 失败: %w", tool.Name(), err)
	}
	return nil
}

// petMessageTool 让桌宠显示一条消息。
type petMessageTool struct{ service *Service }

func (t *petMessageTool) Name() string { return "pet_message" }

func (t *petMessageTool) Description() string {
	return "让桌宠显示一条气泡消息（1 至 2000 字）。"
}

func (t *petMessageTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text": map[string]any{"type": "string", "minLength": 1, "maxLength": 2000},
			"mood": map[string]any{
				"type":        "string",
				"description": "可选情绪提示，例如 happy / thinking / error",
			},
		},
		"required":             []string{"text"},
		"additionalProperties": false,
	}
}

func (t *petMessageTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	if t.service == nil {
		return nil, errors.New("桌宠服务不可用")
	}
	text, _ := args["text"].(string)
	message, err := t.service.Say(text)
	if err != nil {
		return nil, err
	}
	if mood, ok := args["mood"].(string); ok && mood != "" {
		t.service.hooks.Emit(ctx, "mood", map[string]any{"mood": mood})
	}
	return map[string]any{"message": message}, nil
}
