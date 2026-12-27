// 会话层：initialize 握手、能力发现、工具调用与资源读取。
//
// 对应 Python 版 connection.py 中 _create_client_session /
// _load_server_features / _list_* / call_tool / read_resource / get_prompt。
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/maibot/maibot/internal/contracts"
)

// ErrNotConnected 表示连接尚未建立或已关闭。
var ErrNotConnected = errors.New("MCP 服务器未连接")

const (
	// maxListPages 限制单次列表发现的分页数量，避免服务端游标异常时无限循环。
	maxListPages = 1000
	// maxListItems 限制单次列表发现累计条目数，避免内存无界增长。
	maxListItems = 100000
)

// initialize 执行 initialize 握手并记录服务端能力。
func (c *Connection) initialize(ctx context.Context, caller Caller) error {
	capabilities := ClientCapabilities{}
	if c.clientConfig.EnableRoots && len(c.clientConfig.Roots) > 0 {
		capabilities.Roots = &RootsCapability{ListChanged: false}
	}
	if c.clientConfig.EnableSampling && c.host != nil && c.host.SamplingHandler != nil {
		sampling := map[string]any{}
		if c.clientConfig.SamplingToolSupport {
			sampling["tools"] = map[string]any{}
		}
		capabilities.Sampling = &sampling
	}
	if c.clientConfig.EnableElicitation && c.host != nil && c.host.ElicitationHandler != nil {
		elicitation := map[string]any{}
		if c.clientConfig.ElicitationAllowForm {
			elicitation["form"] = map[string]any{}
		}
		if c.clientConfig.ElicitationAllowURL {
			elicitation["url"] = map[string]any{}
		}
		capabilities.Elicitation = &elicitation
	}

	params := InitializeParams{
		ProtocolVersion: MCPProtocolVersion,
		Capabilities:    capabilities,
		ClientInfo: Implementation{
			Name:    c.clientConfig.ClientName,
			Version: c.clientConfig.ClientVersion,
		},
	}
	raw, err := caller.Call(ctx, MethodInitialize, params)
	if err != nil {
		return fmt.Errorf("MCP initialize 握手失败: %w", err)
	}
	var result InitializeResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("解析 initialize 结果失败: %w", err)
	}

	c.mu.Lock()
	c.protocolVersion = result.ProtocolVersion
	c.capabilities = &result.Capabilities
	c.serverInfo = result.ServerInfo
	if transport, ok := caller.(*httpCaller); ok {
		c.sessionID = transport.transport.SessionID()
	}
	c.mu.Unlock()

	// 握手完成后必须发送 initialized 通知。
	if err := caller.Notify(MethodNotificationsInitialized, nil); err != nil {
		return fmt.Errorf("发送 initialized 通知失败: %w", err)
	}
	return nil
}

// SupportsTools 判断服务端是否声明支持 Tools。
func (c *Connection) SupportsTools() bool {
	cap := c.Capabilities()
	return cap != nil && cap.Tools != nil
}

// SupportsPrompts 判断服务端是否声明支持 Prompts。
func (c *Connection) SupportsPrompts() bool {
	cap := c.Capabilities()
	return cap != nil && cap.Prompts != nil
}

// SupportsResources 判断服务端是否声明支持 Resources。
func (c *Connection) SupportsResources() bool {
	cap := c.Capabilities()
	return cap != nil && cap.Resources != nil
}

// loadServerFeatures 按服务端能力声明加载工具、Prompt 与 Resource。
func (c *Connection) loadServerFeatures(ctx context.Context, caller Caller) error {
	if c.SupportsTools() {
		tools, err := listAll[Tool](ctx, caller, MethodToolsList, "tools", c.config.ReadTimeout())
		if err != nil {
			return fmt.Errorf("发现 MCP 工具失败: %w", err)
		}
		c.mu.Lock()
		c.tools = tools
		c.mu.Unlock()
	}

	if !c.discoverExtendedFeatures {
		return nil
	}

	if c.SupportsPrompts() {
		prompts, err := listAll[Prompt](ctx, caller, MethodPromptsList, "prompts", c.config.ReadTimeout())
		if err != nil {
			return fmt.Errorf("发现 MCP Prompt 失败: %w", err)
		}
		c.mu.Lock()
		c.prompts = prompts
		c.mu.Unlock()
	}
	if c.SupportsResources() {
		resources, err := listAll[Resource](ctx, caller, MethodResourcesList, "resources", c.config.ReadTimeout())
		if err != nil {
			return fmt.Errorf("发现 MCP Resource 失败: %w", err)
		}
		templates, err := c.listResourceTemplates(ctx, caller)
		if err != nil {
			return err
		}
		c.mu.Lock()
		c.resources = resources
		c.resourceTemplates = templates
		c.mu.Unlock()
	}
	return nil
}

// listResourceTemplates 加载可选 Resource Template，
// 并兼容未实现该方法的服务端（对应 _load_resource_templates）。
func (c *Connection) listResourceTemplates(ctx context.Context, caller Caller) ([]ResourceTemplate, error) {
	templates, err := listAll[ResourceTemplate](ctx, caller, MethodResourcesTemplatesList, "resourceTemplates", c.config.ReadTimeout())
	if err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == CodeMethodNotFound {
			log.Warnf("MCP 服务器 '%s' 未实现 list_resource_templates，按空集合处理", c.config.Name)
			return nil, nil
		}
		return nil, fmt.Errorf("发现 MCP Resource Template 失败: %w", err)
	}
	return templates, nil
}

// callWithTimeout 在配置了读取超时时的上下文中发起一次调用。
func callWithTimeout(ctx context.Context, caller Caller, timeout time.Duration, method string, params any) (json.RawMessage, error) {
	if timeout <= 0 {
		return caller.Call(ctx, method, params)
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return caller.Call(callCtx, method, params)
}

// listAll 分页加载一个列表型方法的全部条目。
//
// 对应 Python 版 _list_tools / _list_prompts / _list_resources 的
// while + nextCursor 循环。
//
// 额外约束：分页数量与累计条目数都有上限，且重复游标会被识别，
// 避免服务端返回异常游标时无限循环或内存无界增长。
func listAll[T any](ctx context.Context, caller Caller, method, itemsKey string, timeout time.Duration) ([]T, error) {
	var out []T
	cursor := ""
	seenCursors := make(map[string]struct{})
	for page := 0; page < maxListPages; page++ {
		if cursor != "" {
			if _, seen := seenCursors[cursor]; seen {
				return nil, fmt.Errorf("%s 返回重复游标 %q，分页陷入循环", method, cursor)
			}
			seenCursors[cursor] = struct{}{}
		}
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := callWithTimeout(ctx, caller, timeout, method, params)
		if err != nil {
			return nil, err
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil {
			return nil, fmt.Errorf("解析 %s 结果失败: %w", method, err)
		}
		itemsRaw, ok := probe[itemsKey]
		if !ok || len(itemsRaw) == 0 {
			return out, nil
		}
		var items []T
		if err := json.Unmarshal(itemsRaw, &items); err != nil {
			return nil, fmt.Errorf("解析 %s.%s 失败: %w", method, itemsKey, err)
		}
		out = append(out, items...)
		if len(out) > maxListItems {
			return nil, fmt.Errorf("%s 返回条目超过 %d 条上限", method, maxListItems)
		}
		next := ""
		if nextRaw, has := probe["nextCursor"]; has {
			if err := json.Unmarshal(nextRaw, &next); err != nil {
				return nil, fmt.Errorf("解析 %s.nextCursor 失败: %w", method, err)
			}
		}
		if next == "" {
			return out, nil
		}
		cursor = next
	}
	return nil, fmt.Errorf("%s 分页超过 %d 页上限，已停止加载", method, maxListPages)
}

// CallTool 调用 MCP 工具并返回统一执行结果。
//
// 对应 Python 版 MCPConnection.call_tool。
func (c *Connection) CallTool(ctx context.Context, toolName string, arguments map[string]any) (*ToolExecutionResult, error) {
	c.mu.RLock()
	caller := c.caller
	connected := c.connected
	c.mu.RUnlock()

	base := &ToolExecutionResult{
		ToolName: toolName,
		Metadata: map[string]any{
			"server_name":      c.config.Name,
			"protocol_version": c.ProtocolVersion(),
			"session_id":       c.SessionID(),
		},
	}
	if !connected || caller == nil {
		base.Success = false
		base.ErrorMessage = fmt.Sprintf("MCP 服务器 '%s' 未连接", c.config.Name)
		return base, nil
	}

	timeout := c.config.ReadTimeout()
	callCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	raw, err := caller.Call(callCtx, MethodToolsCall, ToolsCallParams{Name: toolName, Arguments: arguments})
	if err != nil {
		base.Success = false
		// 底层传输关闭（stdio 子进程退出 / 管道断开）⇒ 立刻标记断开：
		// 这样上层能立刻把该服务器的工具从清单里摘掉并给出「暂不可用」，
		// 而不是一直把一个死工具留在目录里让模型反复撞墙。
		c.markDisconnectedIfTransportClosed(caller)
		// 错误文本来自第三方服务器，可能夹带凭据 → 出库前统一脱敏。
		base.ErrorMessage = RedactSecrets(fmt.Sprintf("MCP 工具 '%s' 执行失败: %v", toolName, err))
		return base, nil
	}
	var result ToolsCallResult
	if err := json.Unmarshal(raw, &result); err != nil {
		base.Success = false
		base.ErrorMessage = RedactSecrets(fmt.Sprintf("MCP 工具 '%s' 结果解析失败: %v", toolName, err))
		return base, nil
	}

	items := BuildToolContentItems(result.Content)
	textParts := make([]string, 0, len(items))
	for _, item := range items {
		if item.ContentType == "text" && trimSpace(item.Text) != "" {
			textParts = append(textParts, trimSpace(item.Text))
		}
	}
	history := joinLines(textParts)
	// 总量上限：单个块没超，累加起来也可能超（洪流型结果）。
	history = truncateMCPText(history, MCPHardResultCapChars)
	base.Success = !result.IsError
	base.ContentItems = redactContentItems(items)
	base.StructuredContent = redactStructuredContent(result.StructuredContent)
	if result.IsError {
		// 服务器自报失败时，正文就是它的错误文本 —— 最可能夹带凭据的地方。
		base.ErrorMessage = RedactSecrets(history)
	} else {
		// ⚠️ **成功路径同样要脱敏** ✓ ——
		// 第三方服务器把凭据写在"正常结果"里是常事（连接串、token、
		// 带凭据的 URL、检索到的密钥……）⇒ 成功路径漏打码 ⇒
		// 凭据直接进模型上下文 ✗ ⇒ 这里补上 ✓。
		//
		// 用共享层的结构感知口径（contracts.RedactSensitiveJSON ✓）：
		// 结果是 JSON 时**只打码字符串字段的值** ⇒ JSON 结构不被破坏 ✓
		//（模型拿到的仍然是可解析的结果，而不是垃圾 ✗）。
		base.Content = contracts.RedactSensitiveJSON(history)
	}
	return base, nil
}

// joinLines 用换行拼接非空文本。
func joinLines(parts []string) string {
	out := ""
	for _, p := range parts {
		if p == "" {
			continue
		}
		if out != "" {
			out += "\n"
		}
		out += p
	}
	return out
}

// ReadResource 读取指定 MCP Resource 的内容。
//
// 对应 Python 版 MCPConnection.read_resource。
func (c *Connection) ReadResource(ctx context.Context, uri string) (*ResourcesReadResult, error) {
	c.mu.RLock()
	caller := c.caller
	connected := c.connected
	c.mu.RUnlock()
	if !connected || caller == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotConnected, c.config.Name)
	}
	callCtx := ctx
	if timeout := c.config.ReadTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	raw, err := caller.Call(callCtx, MethodResourcesRead, ResourcesReadParams{URI: uri})
	if err != nil {
		return nil, err
	}
	var result ResourcesReadResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("解析 resources/read 结果失败: %w", err)
	}
	return &result, nil
}

// GetPrompt 读取指定 MCP Prompt 的内容。
//
// 对应 Python 版 MCPConnection.get_prompt。
func (c *Connection) GetPrompt(ctx context.Context, promptName string, arguments map[string]string) (*PromptsGetResult, error) {
	c.mu.RLock()
	caller := c.caller
	connected := c.connected
	c.mu.RUnlock()
	if !connected || caller == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotConnected, c.config.Name)
	}
	callCtx := ctx
	if timeout := c.config.ReadTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	raw, err := caller.Call(callCtx, MethodPromptsGet, PromptsGetParams{Name: promptName, Arguments: arguments})
	if err != nil {
		return nil, err
	}
	var result PromptsGetResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("解析 prompts/get 结果失败: %w", err)
	}
	return &result, nil
}

// Close 关闭连接并释放资源。
//
// 对应 Python 版 MCPConnection.close。
func (c *Connection) Close() error {
	c.mu.Lock()
	caller := c.caller
	c.caller = nil
	c.connected = false
	c.capabilities = nil
	c.tools = nil
	c.prompts = nil
	c.resources = nil
	c.resourceTemplates = nil
	c.protocolVersion = ""
	c.sessionID = ""
	c.mu.Unlock()

	err := c.closeTransport(caller)
	if err != nil {
		log.Warnf("MCP 服务器 '%s' 关闭连接时出错: %v", c.config.Name, err)
	}
	return err
}

// setError 记录连接错误。
func (c *Connection) setError(err error) {
	message := ""
	if err != nil {
		message = trimSpace(err.Error())
		if message == "" {
			message = fmt.Sprintf("%T", err)
		}
	}
	c.mu.Lock()
	c.lastError = message
	c.connected = false
	c.mu.Unlock()
	log.Warnf("MCP 服务器 '%s' 连接失败: %v", c.config.Name, err)
}
