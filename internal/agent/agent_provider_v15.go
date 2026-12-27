package agent

// 本文件对应 MaiBot v1.5.0 src/agent/provider.py 的增量实现：
//   - AgentToolContext 提供会话/平台/用户/群信息，用于白名单与重置权限判定；
//   - ListToolSpecsFor：按 allow_users/allow_groups 与可信 Agent 身份过滤工具可见性；
//   - InvokeTool：agent_talk/agent_status/agent_cancel/agent_reset_session/agent_chats/agent_recent；
//   - MCPToolProvider 实现：供 ToolMCPServer 暴露工具与执行调用。
//
// 旧版 contracts.Tool 包装（Tools/RegisterTools）保留用于既有注册面。

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// AgentToolContext 是一次 Agent 工具调用的调用方上下文。
type AgentToolContext struct {
	SessionID   string
	Platform    string
	UserID      string
	GroupID     string
	IsGroupChat bool
}

var agentChatToolNames = map[string]struct{}{
	"agent_talk":   {},
	"agent_status": {},
	"agent_cancel": {},
}

func isAgentChatTool(name string) bool {
	_, ok := agentChatToolNames[name]
	return ok
}

// BuildScopedUserID 构造跨平台用户/群标识：平台小写，user_id 保持原样。
func BuildScopedUserID(platform, userID string) string {
	normalizedPlatform := strings.ToLower(strings.TrimSpace(platform))
	normalizedUserID := strings.TrimSpace(userID)
	if normalizedPlatform == "" || normalizedUserID == "" {
		return ""
	}
	return normalizedPlatform + ":" + normalizedUserID
}

// normalizeOperatorPermissions 规范化允许名单（平台小写，user_id 原样）。
func normalizeOperatorPermissions(list []string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, permission := range list {
		permission = strings.TrimSpace(permission)
		if permission == "" {
			continue
		}
		platform, userID, _ := strings.Cut(permission, ":")
		out[strings.ToLower(strings.TrimSpace(platform))+":"+strings.TrimSpace(userID)] = struct{}{}
	}
	return out
}

func agentToolDefinitionList() []map[string]any {
	return []map[string]any{
		{
			"name": "agent_talk",
			"description": "与独立 Agent 双向图文传话。普通聊天 target 留空；Agent 回信填写 agent_chats 返回的真实 session_id。" +
				"回执表示入队并触发 Planner，不代表已经向 IM 发言。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text":   map[string]any{"type": "string"},
					"target": map[string]any{"type": "string"},
					"images": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "普通聊天填写当前带图消息 ID 或图片 hash；Agent 填工作目录图片路径。",
					},
				},
				"required":             []string{"text"},
				"additionalProperties": false,
			},
		},
		{
			"name": "agent_status",
			"description": "查看 Agent 后端运行状态、当前聊天的在途任务、排队位置、待审批权限、" +
				"最近工具活动与 ACP 计划步骤。",
			"inputSchema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"required":             []string{},
				"additionalProperties": false,
			},
		},
		{
			"name": "agent_cancel",
			"description": "取消排队中或正在执行的外接 Agent 任务，不影响其他聊天。普通聊天仅可取消本聊天发起的任务；" +
				"留空 task_id 时取消本聊天当前运行中的回合。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "要取消的任务 ID；留空时取消当前会话运行中的回合。"},
					"target":  map[string]any{"type": "string", "description": "仅 Agent 自身调用时可指定目标会话 scope_key。"},
				},
				"required":             []string{},
				"additionalProperties": false,
			},
		},
		{
			"name": "agent_reset_session",
			"description": "重置外部 ACP 会话上下文，使下一次任务重新建立全新外部会话。" +
				"仅限 WebUI、受信任 Agent 或明确在 allow_users 中的私聊用户调用；群聊默认禁止通过对话重置。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{"type": "string", "description": "仅 Agent 自身调用时可指定目标会话 scope_key。"},
				},
				"required":             []string{},
				"additionalProperties": false,
			},
		},
		{
			"name":        "agent_chats",
			"description": "列出已加载的真实聊天流及其名称和最近活跃时间。",
			"inputSchema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"required":             []string{},
				"additionalProperties": false,
			},
		},
		{
			"name":        "agent_recent",
			"description": "读取真实聊天流历史，limit 默认 20，0 为全部。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{"type": "string"},
					"limit":  map[string]any{"type": "integer", "minimum": 0, "default": 20},
				},
				"required":             []string{"target"},
				"additionalProperties": false,
			},
		},
	}
}

func cloneToolSchemaMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (p *AgentToolProvider) allowedConfig() (configEnabled bool, allowUsers, allowGroups []string, cfgOK bool) {
	if p == nil || p.svc == nil {
		return false, nil, nil, false
	}
	cfg := p.svc.Config()
	return cfg.Enabled, cfg.AllowUsers, cfg.AllowGroups, true
}

// AllowedChat 按聊天类型检查白名单；Agent 自身会话始终放行。
func (p *AgentToolProvider) AllowedChat(ctx *AgentToolContext) bool {
	if ctx != nil && ctx.SessionID != "" && ctx.SessionID == AgentID {
		return true
	}
	_, users, groups, ok := p.allowedConfig()
	if !ok {
		return false
	}
	if len(users) == 0 && len(groups) == 0 {
		return true
	}
	if ctx == nil {
		return false
	}
	if ctx.IsGroupChat || ctx.GroupID != "" {
		target := BuildScopedUserID(ctx.Platform, ctx.GroupID)
		if target == "" {
			return false
		}
		_, allowed := normalizeOperatorPermissions(groups)[target]
		return allowed
	}
	target := BuildScopedUserID(ctx.Platform, ctx.UserID)
	if target == "" {
		return false
	}
	_, allowed := normalizeOperatorPermissions(users)[target]
	return allowed
}

// CanResetSession 破坏性会话重置仅允许 Agent 自身或明确在 allow_users 中的私聊用户。
func (p *AgentToolProvider) CanResetSession(ctx *AgentToolContext) bool {
	if ctx == nil {
		return false
	}
	if ctx.SessionID != "" && ctx.SessionID == AgentID {
		return true
	}
	if ctx.IsGroupChat || ctx.GroupID != "" {
		return false
	}
	_, users, _, ok := p.allowedConfig()
	if !ok {
		return false
	}
	normalizedUsers := normalizeOperatorPermissions(users)
	if len(normalizedUsers) == 0 {
		return false
	}
	target := BuildScopedUserID(ctx.Platform, ctx.UserID)
	if target == "" {
		return false
	}
	_, allowed := normalizedUsers[target]
	return allowed
}

// ListToolSpecsFor 按调用方上下文过滤可用工具声明（metadata.visibility）。
func (p *AgentToolProvider) ListToolSpecsFor(ctx *AgentToolContext) []map[string]any {
	enabled, _, _, ok := p.allowedConfig()
	if !ok || !enabled {
		return []map[string]any{}
	}
	if !p.AllowedChat(ctx) {
		return []map[string]any{}
	}
	trusted := ctx != nil && ctx.SessionID == AgentID
	canReset := p.CanResetSession(ctx)
	out := make([]map[string]any, 0, 6)
	for _, definition := range agentToolDefinitionList() {
		name, _ := definition["name"].(string)
		if !trusted {
			if name == "agent_reset_session" {
				if !canReset {
					continue
				}
			} else if !isAgentChatTool(name) {
				continue
			}
		}
		visibility := "deferred"
		if trusted {
			visibility = "visible"
		}
		out = append(out, map[string]any{
			"name":        definition["name"],
			"description": definition["description"],
			"inputSchema": cloneToolSchemaMap(definition["inputSchema"].(map[string]any)),
			"metadata":    map[string]any{"visibility": visibility},
		})
	}
	return out
}

func argString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	value, ok := args[key]
	if !ok || value == nil {
		return ""
	}
	return anyToString(value)
}

func argImages(args map[string]any) ([]string, error) {
	if args == nil {
		return nil, nil
	}
	raw, exists := args["images"]
	if !exists || raw == nil {
		return nil, nil
	}
	switch list := raw.(type) {
	case []string:
		out := make([]string, len(list))
		copy(out, list)
		return out, nil
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			text, ok := item.(string)
			if !ok {
				return nil, errors.New("images 必须是非空图片引用组成的列表")
			}
			out = append(out, text)
		}
		return out, nil
	default:
		return nil, errors.New("images 必须是非空图片引用组成的列表")
	}
}

// InvokeTool 执行 Agent 工具并返回结构化结果（对应 Python AgentToolProvider.invoke）。
func (p *AgentToolProvider) InvokeTool(
	ctx context.Context,
	toolCtx *AgentToolContext,
	name string,
	args map[string]any,
) (map[string]any, error) {
	if toolCtx == nil {
		return nil, errors.New("Agent 工具需要可信执行上下文。")
	}
	if !p.AllowedChat(toolCtx) {
		return nil, errors.New("当前聊天没有指挥外接 Agent 的权限。")
	}
	if p == nil || p.svc == nil {
		return nil, errors.New("Agent 服务不可用")
	}
	if _, err := p.svc.RequireAgent(); err != nil {
		return nil, err
	}
	trusted := toolCtx.SessionID == AgentID
	if name == "agent_reset_session" {
		if !p.CanResetSession(toolCtx) {
			return nil, errors.New("群聊或未显式授权的私聊不支持通过对话重置外部 Agent 会话，请在 WebUI 操作。")
		}
	} else if !isAgentChatTool(name) {
		if err := p.svc.RequireOwner(toolCtx.SessionID); err != nil {
			return nil, err
		}
	}
	switch name {
	case "agent_talk":
		imageRefs, err := argImages(args)
		if err != nil {
			return nil, err
		}
		return MessagingTell(p.svc, p.sessions, toolCtx.SessionID,
			argString(args, "text"), argString(args, "target"), imageRefs)
	case "agent_status":
		if trusted {
			return p.svc.Status(), nil
		}
		chatID := toolCtx.SessionID
		return p.svc.StatusForChat(&chatID), nil
	case "agent_cancel":
		taskID := argString(args, "task_id")
		scopeKey := ""
		if trusted {
			scopeKey = argString(args, "target")
		}
		var callerChatID *string
		if !trusted {
			id := toolCtx.SessionID
			callerChatID = &id
		}
		return p.svc.CancelTask(taskID, scopeKey, callerChatID)
	case "agent_reset_session":
		scopeKey := ""
		if trusted {
			scopeKey = argString(args, "target")
		}
		var callerChatID *string
		if !trusted {
			id := toolCtx.SessionID
			callerChatID = &id
		}
		return p.svc.ResetSession(scopeKey, callerChatID)
	case "agent_chats":
		if p.sessions == nil {
			return nil, errors.New("未配置聊天流目录")
		}
		return map[string]any{"chats": MessagingChats(p.sessions)}, nil
	case "agent_recent":
		if p.sessions == nil {
			return nil, errors.New("未配置聊天流目录")
		}
		target := argString(args, "target")
		limit := 20
		if args != nil {
			if rawLimit, exists := args["limit"]; exists && rawLimit != nil {
				parsed, ok := intValue(rawLimit)
				if !ok {
					return nil, errors.New("limit 必须是非负整数")
				}
				limit = parsed
			}
		}
		return MessagingRecent(p.sessions, target, limit)
	default:
		return nil, fmt.Errorf("未知 Agent 工具：%s", name)
	}
}

func isKnownAgentToolName(name string) bool {
	for _, def := range agentToolDefinitionList() {
		if def["name"] == name {
			return true
		}
	}
	return false
}

// MCPListTools 实现 MCPToolProvider：返回当前会话可见工具定义。
func (p *AgentToolProvider) MCPListTools(ctx context.Context, sessionID string) ([]map[string]any, error) {
	specs := p.ListToolSpecsFor(&AgentToolContext{SessionID: sessionID})
	out := make([]map[string]any, 0, len(specs))
	for _, spec := range specs {
		out = append(out, map[string]any{
			"name":        spec["name"],
			"description": spec["description"],
			"inputSchema": spec["inputSchema"],
		})
	}
	return out, nil
}

// MCPCallTool 实现 MCPToolProvider：执行工具并包装为 CallToolResult。
func (p *AgentToolProvider) MCPCallTool(
	ctx context.Context,
	sessionID, name string,
	args map[string]any,
) (map[string]any, bool, error) {
	if !isKnownAgentToolName(name) {
		return nil, false, nil
	}
	result, err := p.InvokeTool(ctx, &AgentToolContext{SessionID: sessionID}, name, args)
	if err != nil {
		return map[string]any{
			"content": []any{map[string]any{"type": "text", "text": err.Error()}},
			"isError": true,
		}, true, nil
	}
	return map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": marshalToolResult(result)}},
		"isError":           false,
		"structuredContent": result,
	}, true, nil
}
