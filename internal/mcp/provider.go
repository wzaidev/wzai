// MCP 工具 Provider。
//
// 对应 Python 版 src/mcp_module/provider.py 的 MCPToolProvider：
// 基于进程级 MCPService 暴露统一工具能力，同时适配 Go 版的
// contracts.Tool / contracts.ToolRegistry 与 llm.ToolOption。
package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/llm"
)

// ProviderName 是 MCP 工具提供方的标识。
const ProviderName = "mcp"

// Provider 是基于进程级 MCPService 的轻量工具 Provider。
type Provider struct {
	service *Service
}

// NewProvider 创建 MCP 工具 Provider。
func NewProvider(service *Service) *Provider {
	return &Provider{service: service}
}

// Service 返回底层共享服务。
func (p *Provider) Service() *Service { return p.service }

// ListTools 返回全部 MCP 工具的 LLM 定义。
func (p *Provider) ListTools(ctx context.Context) []llm.ToolOption {
	_ = ctx
	return p.service.ToolOptions()
}

// ListToolSpecs 返回全部 MCP 工具的统一声明。
func (p *Provider) ListToolSpecs(ctx context.Context) []ToolSpec {
	_ = ctx
	return p.service.ListToolSpecs()
}

// ToolConnected 报告指定可达 MCP 工具所属服务器当前是否在线。
//
// 实现了 MCPBridge 的可选连通性接口：桥接据此过滤陈旧快照并给出
// 「暂不可用」而不是把调用打到已经断开的服务器。
func (p *Provider) ToolConnected(toolName string) bool {
	if p == nil || p.service == nil {
		return false
	}
	return p.service.ToolConnected(toolName)
}

// Invoke 执行指定 MCP 工具。
func (p *Provider) Invoke(ctx context.Context, toolName string, arguments map[string]any) (*ToolExecutionResult, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	return p.service.CallToolInvocation(ctx, ToolCallRequest{
		ToolName:  toolName,
		Arguments: arguments,
	}, "", ""), nil
}

// MCPTool 是把单个 MCP 工具适配为 contracts.Tool 的包装。
type MCPTool struct {
	spec     ToolSpec
	provider *Provider
	// chatSessionID / streamID 用于统计审计。
	chatSessionID string
	streamID      string
}

// NewTool 包装一个 MCP 工具。
func NewTool(spec ToolSpec, provider *Provider) *MCPTool {
	return &MCPTool{spec: spec, provider: provider}
}

// Name 返回工具名。
func (t *MCPTool) Name() string { return t.spec.Name }

// Description 返回工具描述。
func (t *MCPTool) Description() string { return t.spec.BuildLLMDescription() }

// Parameters 返回 JSON Schema。
func (t *MCPTool) Parameters() map[string]any { return t.spec.ParametersSchema }

// Execute 执行工具；返回值会序列化后回传给模型。
func (t *MCPTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	result := t.provider.service.CallToolInvocation(ctx, ToolCallRequest{
		ToolName:  t.spec.Name,
		Arguments: args,
	}, t.chatSessionID, t.streamID)
	if !result.Success {
		// 错误文本会回灌给模型，出库前脱敏（见 redact.go）。
		return nil, fmt.Errorf("%s", RedactSecrets(result.ErrorMessage))
	}
	if result.StructuredContent != nil {
		return result.StructuredContent, nil
	}
	return result.Content, nil
}

// ToToolOption 转换为模型可用的工具定义。
func (t *MCPTool) ToToolOption() llm.ToolOption { return t.spec.ToToolOption() }

// WithChatContext 返回带聊天会话审计信息的新工具。
func (t *MCPTool) WithChatContext(sessionID, streamID string) *MCPTool {
	return &MCPTool{
		spec:          t.spec,
		provider:      t.provider,
		chatSessionID: sessionID,
		streamID:      streamID,
	}
}

// Registry 把 MCP 工具注册到统一工具注册表。
//
// 对应 Python 版把 MCPToolProvider 挂进 runtime 工具注册表的流程。
func Registry(sink contracts.ToolRegistry, provider *Provider) (int, error) {
	if provider == nil {
		return 0, nil
	}
	specs := provider.ListToolSpecs(context.Background())
	if len(specs) == 0 {
		return 0, nil
	}
	count := 0
	for _, spec := range specs {
		// 同名工具必须**跳过**而不是覆盖：contracts.ToolRegistry 的实现允许静默覆盖
		// （应用层的 simpleToolRegistry 就是这样），不自己拦一道的话，
		// 一个 MCP 服务器就能顶掉同名的内置工具。
		// 这也让下面那句「已存在同名工具时跳过」的注释真正成立。
		if _, exists := sink.Get(spec.Name); exists {
			log.Warnf("MCP 工具 '%s' 与已有工具同名，跳过注册", spec.Name)
			continue
		}
		if err := sink.Register(NewTool(spec, provider)); err != nil {
			// 注册失败（如同名工具已存在）时跳过，不影响其它工具。
			log.Warnf("注册 MCP 工具 '%s' 失败: %v", spec.Name, err)
			continue
		}
		count++
	}
	return count, nil
}

// CallJSON 提供 map[string]any 参数的 JSON 版本入口，便于 IPC / 插件调用。
func (p *Provider) CallJSON(ctx context.Context, toolName string, argsJSON json.RawMessage) (string, error) {
	var args map[string]any
	if len(argsJSON) > 0 {
		if err := json.Unmarshal(argsJSON, &args); err != nil {
			return "", fmt.Errorf("解析 MCP 工具参数失败: %w", err)
		}
	}
	result := p.service.CallToolInvocation(ctx, ToolCallRequest{ToolName: toolName, Arguments: args}, "", "")
	if !result.Success {
		return "", fmt.Errorf("%s", RedactSecrets(result.ErrorMessage))
	}
	return result.Content, nil
}
