// 本文件对应 Python 版 src/agent/provider.py：
// 外接 Agent 的传话与状态工具（agent_talk / agent_status / agent_cancel /
// agent_reset_session / agent_chats / agent_recent），电脑工具由 internal/computer 独立提供。
//
// v1.5.0 增量：旧版 contracts.Tool 包装（Tools / RegisterTools）现在全部桥接到
// 带调用方上下文的 rich provider（ListToolSpecsFor / InvokeTool），不再走旧版
// EnqueueRelay 简化路径。调用方上下文通过 WithAgentToolContext 注入 context；
// 未提供调用方上下文时 fail closed，避免把不可信调用当成 Agent 自身会话。

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/contracts"
)

// ChatDirectoryInfo 是聊天流目录中的一条记录。
type ChatDirectoryInfo struct {
	SessionID  string `json:"session_id"`
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	LastActive string `json:"last_active,omitempty"`
}

// SessionDirectory 由聊天模块实现，向 Agent 工具提供真实聊天流查询能力。
type SessionDirectory interface {
	ListSessions() []ChatDirectoryInfo
	RecentMessages(sessionID string, limit int) (string, error)
}

// marshalToolResult 序列化工具结果，便于调试与 MCP 回传。
func marshalToolResult(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(data)
}

type agentToolContextKey struct{}

// WithAgentToolContext 把调用方上下文注入 context，供旧版 contracts.Tool 包装使用。
func WithAgentToolContext(ctx context.Context, toolCtx *AgentToolContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if toolCtx == nil {
		return ctx
	}
	copied := *toolCtx
	return context.WithValue(ctx, agentToolContextKey{}, &copied)
}

// AgentToolContextFrom 从 context 读取调用方上下文。
//
// 优先读取 WithAgentToolContext 注入的完整上下文；缺失时回退到 authz 的会话键
// （仅含 SessionID，用于白名单判定与可信 Agent 会话）。两者都没有时返回 nil。
func AgentToolContextFrom(ctx context.Context) *AgentToolContext {
	if ctx == nil {
		return nil
	}
	if value, ok := ctx.Value(agentToolContextKey{}).(*AgentToolContext); ok && value != nil {
		copied := *value
		return &copied
	}
	if sessionID := authz.SessionKeyFrom(ctx); sessionID != "" {
		return &AgentToolContext{SessionID: sessionID}
	}
	return nil
}

// AgentToolProvider 注册 Agent 相关工具。
type AgentToolProvider struct {
	svc      *Service
	sessions SessionDirectory
}

// NewAgentToolProvider 创建工具提供者。
func NewAgentToolProvider(svc *Service) *AgentToolProvider {
	return &AgentToolProvider{svc: svc}
}

// SetSessionDirectory 注入聊天流目录。
func (p *AgentToolProvider) SetSessionDirectory(directory SessionDirectory) {
	p.sessions = directory
}

// RegisterTools 把 Agent 工具登记到注册器。
func (p *AgentToolProvider) RegisterTools(reg contracts.ToolRegistry) error {
	if reg == nil {
		return errors.New("工具注册器不能为空")
	}
	for _, tool := range p.Tools() {
		if err := reg.Register(tool); err != nil {
			return fmt.Errorf("注册 Agent 工具 %s 失败: %w", tool.Name(), err)
		}
	}
	return nil
}

func agentToolDefinitionFor(name string) map[string]any {
	for _, definition := range agentToolDefinitionList() {
		if stringValueOrEmpty(definition["name"]) == name {
			return definition
		}
	}
	return nil
}

// Tools 返回 Agent 工具列表（旧版 contracts.Tool 包装，执行时桥接 rich provider）。
func (p *AgentToolProvider) Tools() []contracts.Tool {
	definitions := agentToolDefinitionList()
	out := make([]contracts.Tool, 0, len(definitions))
	for _, definition := range definitions {
		name := stringValueOrEmpty(definition["name"])
		schema, _ := definition["inputSchema"].(map[string]any)
		out = append(out, &agentProviderTool{
			provider:    p,
			name:        name,
			description: stringValueOrEmpty(definition["description"]),
			parameters:  cloneToolSchemaMap(schema),
		})
	}
	return out
}

// agentProviderTool 是 contracts.Tool 到 rich AgentToolProvider 的桥接实现。
type agentProviderTool struct {
	provider    *AgentToolProvider
	name        string
	description string
	parameters  map[string]any
}

func (t *agentProviderTool) Name() string        { return t.name }
func (t *agentProviderTool) Description() string { return t.description }
func (t *agentProviderTool) Parameters() map[string]any {
	return cloneToolSchemaMap(t.parameters)
}

// Execute 从 context 提取调用方上下文并转发到 rich provider InvokeTool。
//
// 调用方上下文缺失时返回错误（fail closed）：旧版契约工具不再退回到绕过
// 白名单/身份判定的简化实现。
func (t *agentProviderTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	if t.provider == nil || t.provider.svc == nil {
		return nil, errors.New("Agent 服务不可用")
	}
	toolCtx := AgentToolContextFrom(ctx)
	if toolCtx == nil {
		return nil, errors.New("Agent 工具需要可信执行上下文。")
	}
	result, err := t.provider.InvokeTool(ctx, toolCtx, t.name, args)
	if err != nil {
		return nil, err
	}
	return result, nil
}
