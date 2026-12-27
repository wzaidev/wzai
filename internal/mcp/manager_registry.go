// Manager 的注册表与查询入口。
//
// 对应 Python 版 manager.py 的 _register_* / get_*_specs / call_tool_invocation /
// get_status_snapshot 部分。
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/llm"
)

// registerToolsLocked 注册单个服务器暴露的 MCP 工具。
//
// 裸名归属表：同名工具**先到先得**（与 Python 参考实现
// `reference/MaiBot/src/mcp_module/manager.py` 的
// `self._tool_to_server.setdefault(tool_name, server_name)` 一致）。
//
// 注意：本端口**没有**把 `mcp__<server>__<tool>` 作为常规命名口径
// （那是 hermes-agent 的约定，不是 MaiBot 的），
// 所以同名工具里**只有第一个服务器的那个**能用裸名调用。
// 但"后来者完全不可达"是个坏结果（工具明明存在却调不动，
// 很容易被误判成模型的问题），所以这里给后来的同名工具
// **补一个带服务器前缀的兜底可达名**（`<server>__<tool>`），
// 两个同名工具因此都能被模型看到、都能被调到。
// ToolAuthzRegistrar 回调：把 MCP 工具的**权限键**交给宿主登记进权限表。
//
// ⚠️ **传的是完整名**（`<server>__<tool>` ✓）—— **不是可达名** ✓ ⇒
// 因为可达名**可能是裸名** ✓ ⇒ 裸名会与内置工具**撞名字空间** ✗✗
// ⇒ 登记用完整名 ⇒「一个叫 `reply` 的 MCP 工具」**不会**继承内置 `reply` 的权限级别 ✗ ✓。
type ToolAuthzRegistrar func(authzKey string)

// toolAuthzRegistrar 是全局的登记回调（MCP 管理器是包级单例语义 ✓）。
var (
	toolAuthzRegistrarMu sync.RWMutex
	toolAuthzRegistrar   ToolAuthzRegistrar
)

// SetToolAuthzRegistrar 设置「把 MCP 工具登记进权限表」的回调；传 nil 即关闭。
//
// 用途：宿主把每个 MCP 工具按「**显式开放**」登记 ⇒
// ①「未登记 ⇒ 开放 + 告警」的**噪音消失** ✓ ⇒
// ②**显式开放**与「**漏登记**」从此**可区分** ✓ ✓。
func SetToolAuthzRegistrar(fn ToolAuthzRegistrar) {
	toolAuthzRegistrarMu.Lock()
	defer toolAuthzRegistrarMu.Unlock()
	toolAuthzRegistrar = fn
}

// notifyToolAuthzRegistrar 通知宿主登记一个 MCP 工具的权限键（回调为空则跳过 ✓）。
func notifyToolAuthzRegistrar(authzKey string) {
	toolAuthzRegistrarMu.RLock()
	fn := toolAuthzRegistrar
	toolAuthzRegistrarMu.RUnlock()
	if fn == nil || authzKey == "" {
		return
	}
	fn(authzKey)
}

func (m *Manager) registerToolsLocked(serverName string, conn *Connection) int {
	count := 0
	// 工具过滤（include/exclude）：被排除的工具**不注册**，
	// 因此不会出现在 ToolSpecs / ToolOptions 里（模型看不到，也调不到）。
	// 没配过滤时全部放行（默认行为不变）。
	filter := conn.Config().ToolFilter
	for _, tool := range conn.Tools() {
		if !MatchToolFilter(tool.Name, filter) {
			continue
		}
		reachable := tool.Name
		existing, exists := m.toolToServer[tool.Name]
		switch {
		case !exists:
			// 裸名归第一个服务器（与参考实现的 setdefault 一致）。
			m.toolToServer[tool.Name] = serverName
		case existing != serverName:
			// 同名冲突：裸名仍归先注册的那个，但**不能**让后来者彻底不可达。
			alias := m.uniquePrefixedToolNameLocked(serverName, tool.Name)
			m.toolToServer[alias] = serverName
			reachable = alias
			log.Warnf("MCP 工具 '%s' 来自 %s，与 %s 冲突：裸名通道仍归 %s，该工具另以可达名 '%s' 注册（两个同名工具都可调用）",
				tool.Name, serverName, existing, existing, alias)
		}
		m.setServerToolNameLocked(serverName, tool.Name, reachable)
		// 登记**完整名**到权限表 ✓（不是可达名 ✓ —— 裸名会与内置工具撞名字空间 ✗）。
		notifyToolAuthzRegistrar(BuildPrefixedToolName(serverName, tool.Name))
		count++
	}
	return count
}

// uniquePrefixedToolNameLocked 生成一个未被占用的兜底可达名。
//
// 候选名本身可能撞上别的工具裸名（例如服务器 "a" 暴露的工具就叫
// "b__search"），这时按序号继续派生（同样走长度封顶，保证确定性与上限）。
func (m *Manager) uniquePrefixedToolNameLocked(serverName, toolName string) string {
	candidate := BuildPrefixedToolName(serverName, toolName)
	for i := 2; ; i++ {
		if _, taken := m.toolToServer[candidate]; !taken {
			return candidate
		}
		candidate = BuildPrefixedToolName(serverName, toolName+"_"+strconv.Itoa(i))
	}
}

// setServerToolNameLocked 记录"服务器 → 原始工具名 → 可达名"。
func (m *Manager) setServerToolNameLocked(serverName, toolName, reachable string) {
	if m.serverToolNames == nil {
		m.serverToolNames = map[string]map[string]string{}
	}
	names, ok := m.serverToolNames[serverName]
	if !ok {
		names = map[string]string{}
		m.serverToolNames[serverName] = names
	}
	names[toolName] = reachable
}

// reachableToolNameLocked 返回该服务器上这个工具的可达名。
//
// 通常就是裸名；只有同名冲突时才是兜底名。调用方需持有锁。
func (m *Manager) reachableToolNameLocked(serverName, toolName string) string {
	if names, ok := m.serverToolNames[serverName]; ok {
		if reachable, ok := names[toolName]; ok && reachable != "" {
			return reachable
		}
	}
	return toolName
}

// originalToolNameLocked 返回可达名对应的**原始**工具名。
//
// 模型用可达名调用，服务器只认原始名 —— 调用前必须换回去。
// 找不到对应关系时返回空串（调用方按原样使用）。
func (m *Manager) originalToolNameLocked(serverName, reachableName string) string {
	if names, ok := m.serverToolNames[serverName]; ok {
		for original, reachable := range names {
			if reachable == reachableName {
				return original
			}
		}
	}
	return ""
}

// AuthzKey 返回可达工具名对应的 **authz 判定键**（完整名 `<server>__<tool>`）。
//
// 为什么不用可达名本身：可达名默认是**裸名**（同名冲突时才是带前缀的兜底名），
// 而裸名与内置工具共享名字空间 —— 一个叫 `reply` 的 MCP 工具会去查内置
// `reply` 的权限级别，于是**继承了别人的权限**（越权面）✗。
// 判定键一律换成完整名 ⇒ MCP 工具与内置工具**分属不同名字空间** ✓。
//
// 找不到映射时返回原名（调用方按"未登记"处理 ⇒ 开放，与既有口径一致 ✓）。
func (m *Manager) AuthzKey(reachable string) string {
	reachable = strings.TrimSpace(reachable)
	if reachable == "" {
		return reachable
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	server, ok := m.toolToServer[reachable]
	if !ok || server == "" {
		return reachable
	}
	original := m.originalToolNameLocked(server, reachable)
	if original == "" {
		original = reachable
	}
	return BuildPrefixedToolName(server, original)
}

// registerPromptsLocked 注册 Prompt，重名时跳过并告警。
func (m *Manager) registerPromptsLocked(serverName string, conn *Connection) int {
	count := 0
	for _, prompt := range conn.Prompts() {
		if existing, ok := m.promptToServer[prompt.Name]; ok {
			log.Warnf("MCP Prompt '%s' (来自 %s) 与 %s 冲突，已跳过", prompt.Name, serverName, existing)
			continue
		}
		m.promptToServer[prompt.Name] = serverName
		count++
	}
	return count
}

// registerResourcesLocked 注册 Resource，URI 冲突时跳过。
func (m *Manager) registerResourcesLocked(serverName string, conn *Connection) int {
	count := 0
	for _, resource := range conn.Resources() {
		if existing, ok := m.resourceToServer[resource.URI]; ok {
			log.Warnf("MCP Resource '%s' (来自 %s) 与 %s 冲突，已跳过", resource.URI, serverName, existing)
			continue
		}
		m.resourceToServer[resource.URI] = serverName
		count++
	}
	return count
}

// registerResourceTemplatesLocked 注册 Resource Template。
func (m *Manager) registerResourceTemplatesLocked(serverName string, conn *Connection) int {
	count := 0
	for _, tpl := range conn.ResourceTemplates() {
		if existing, ok := m.resourceTemplateToServer[tpl.URITemplate]; ok {
			log.Warnf("MCP Resource Template '%s' (来自 %s) 与 %s 冲突，已跳过", tpl.URITemplate, serverName, existing)
			continue
		}
		m.resourceTemplateToServer[tpl.URITemplate] = serverName
		count++
	}
	return count
}

// ToolSpecs 返回全部已注册 MCP 工具的统一声明。
//
// 工具名用**可达名**：裸名归先注册的服务器，同名冲突时后来者用
// "<server>__<tool>" 形式的兜底名 —— 这样两个同名工具都会出现在清单里，
// 模型能看到并分别调用。
func (m *Manager) ToolSpecs() []ToolSpec {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := sortedKeys(m.connections)
	specs := make([]ToolSpec, 0, len(names))
	for _, serverName := range names {
		conn := m.connections[serverName]
		// 已断开的服务器不再暴露工具：把死工具留在清单里只会让模型
		// 反复调用一个不可能成功的工具。
		if conn == nil || !conn.IsConnected() {
			continue
		}
		filter := conn.Config().ToolFilter
		for _, tool := range conn.Tools() {
			// 工具过滤：被排除的工具不出现在清单里（模型看不到）。
			if !MatchToolFilter(tool.Name, filter) {
				continue
			}
			toolName := m.reachableToolNameLocked(serverName, tool.Name)
			description := strings.TrimSpace(tool.Description)
			if description == "" {
				description = fmt.Sprintf("来自 %s 的 MCP 工具", serverName)
			}
			if toolName != tool.Name {
				// 兜底可达名：告诉模型这是同名工具的消歧版本。
				description = fmt.Sprintf("%s（同名工具消歧：来自服务器 %s）", description, serverName)
			}
			specs = append(specs, ToolSpec{
				Name:             toolName,
				Title:            tool.Title,
				Description:      description,
				ParametersSchema: BuildParametersSchema(tool),
				ProviderName:     "mcp",
				ProviderType:     "mcp",
				Annotation:       BuildToolAnnotation(tool.Annotations),
				ServerName:       serverName,
			})
		}
	}
	return specs
}

// ToolOptions 把 MCP 工具导出为 llm.ToolOption 列表，供模型调用层使用。
//
// 与 Python 版 get_openai_tools 一致：跳过内置重名工具，
// 并且只保留每个裸名首次注册（即归属匹配）的那一项。
func (m *Manager) ToolOptions() []llm.ToolOption {
	specs := m.ToolSpecs()
	out := make([]llm.ToolOption, 0, len(specs))
	for _, spec := range specs {
		if _, isBuiltin := BuiltinToolNames[spec.Name]; isBuiltin {
			continue
		}
		m.mu.RLock()
		owner := m.toolToServer[spec.Name]
		m.mu.RUnlock()
		if owner != spec.ServerName {
			continue
		}
		out = append(out, spec.ToToolOption())
	}
	return out
}

// PromptSpecs 返回全部已注册 Prompt 声明。
func (m *Manager) PromptSpecs() []Prompt {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Prompt
	for _, serverName := range sortedKeys(m.connections) {
		for _, prompt := range m.connections[serverName].Prompts() {
			if m.promptToServer[prompt.Name] == serverName {
				out = append(out, prompt)
			}
		}
	}
	return out
}

// ResourceSpecs 返回全部已注册 Resource 声明。
func (m *Manager) ResourceSpecs() []Resource {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Resource
	for _, serverName := range sortedKeys(m.connections) {
		for _, resource := range m.connections[serverName].Resources() {
			if m.resourceToServer[resource.URI] == serverName {
				out = append(out, resource)
			}
		}
	}
	return out
}

// ResourceTemplateSpecs 返回全部已注册 Resource Template 声明。
func (m *Manager) ResourceTemplateSpecs() []ResourceTemplate {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []ResourceTemplate
	for _, serverName := range sortedKeys(m.connections) {
		for _, tpl := range m.connections[serverName].ResourceTemplates() {
			if m.resourceTemplateToServer[tpl.URITemplate] == serverName {
				out = append(out, tpl)
			}
		}
	}
	return out
}

// IsMCPTool 判断名称是否为已注册 MCP 工具。
func (m *Manager) IsMCPTool(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.toolToServer[name]
	return ok
}

// IsMCPResource 判断 URI 是否为已注册 MCP Resource。
func (m *Manager) IsMCPResource(uri string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.resourceToServer[uri]
	return ok
}

// ServerForTool 返回工具归属的服务器名。
func (m *Manager) ServerForTool(name string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	server, ok := m.toolToServer[name]
	return server, ok
}

// ToolCallRequest 是一次统一工具调用请求，对应 Python 版 ToolInvocation。
type ToolCallRequest struct {
	ToolName  string
	Arguments map[string]any
	// Metadata 可携带 mcp_server_name 等路由信息。
	Metadata map[string]any
}

// CallToolRequest 执行统一的 MCP 工具调用。
//
// 对应 Python 版 MCPManager.call_tool_invocation。
func (m *Manager) CallToolRequest(ctx context.Context, invocation ToolCallRequest) *ToolExecutionResult {
	serverName := ""
	if invocation.Metadata != nil {
		if v, ok := invocation.Metadata["mcp_server_name"].(string); ok {
			serverName = v
		}
	}
	m.mu.RLock()
	if serverName == "" {
		serverName = m.toolToServer[invocation.ToolName]
	}
	conn := m.connections[serverName]
	// 模型看到的是**可达名**（同名冲突时是 "<server>__<tool>" 兜底名），
	// 而服务器只认自己的工具名 —— 这里把可达名换回原始工具名。
	lookupName := invocation.ToolName
	if serverName != "" {
		if original := m.originalToolNameLocked(serverName, invocation.ToolName); original != "" {
			lookupName = original
		}
	}
	m.mu.RUnlock()

	result := &ToolExecutionResult{ToolName: invocation.ToolName}
	if conn == nil {
		result.Success = false
		result.ErrorMessage = fmt.Sprintf("MCP 工具 '%s' 未找到", invocation.ToolName)
		return result
	}
	found := false
	for _, tool := range conn.Tools() {
		if tool.Name == lookupName {
			found = true
			break
		}
	}
	if !found {
		result.Success = false
		result.ErrorMessage = fmt.Sprintf("MCP 服务器 '%s' 未提供工具 '%s'", serverName, lookupName)
		return result
	}
	out, err := conn.CallTool(ctx, lookupName, invocation.Arguments)
	if err != nil {
		result.Success = false
		result.ErrorMessage = err.Error()
		return result
	}
	// 对外仍报告模型请求的名字（可达名），方便模型与日志对齐。
	if out != nil {
		out.ToolName = invocation.ToolName
	}
	return out
}

// CallTool 兼容旧接口，返回工具文本结果。
func (m *Manager) CallTool(ctx context.Context, toolName string, arguments map[string]any) (string, error) {
	result := m.CallToolRequest(ctx, ToolCallRequest{ToolName: toolName, Arguments: arguments})
	if !result.Success {
		return "", fmt.Errorf("%s", result.ErrorMessage)
	}
	return result.Content, nil
}

// ReadResource 读取指定 Resource 内容。
func (m *Manager) ReadResource(ctx context.Context, uri string) (json.RawMessage, error) {
	m.mu.RLock()
	serverName := m.resourceToServer[uri]
	conn := m.connections[serverName]
	m.mu.RUnlock()
	if conn == nil {
		return nil, fmt.Errorf("MCP Resource '%s' 未找到", uri)
	}
	result, err := conn.ReadResource(ctx, uri)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

// GetPrompt 读取指定 Prompt 内容。
func (m *Manager) GetPrompt(ctx context.Context, name string, args map[string]string) (*PromptsGetResult, error) {
	m.mu.RLock()
	serverName := m.promptToServer[name]
	conn := m.connections[serverName]
	m.mu.RUnlock()
	if conn == nil {
		return nil, fmt.Errorf("MCP Prompt '%s' 未找到", name)
	}
	return conn.GetPrompt(ctx, name, args)
}

// ToolSummary 返回所有已注册工具的摘要文本（对应 get_tool_summary）。
func (m *Manager) ToolSummary() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	parts := make([]string, 0, len(m.connections))
	for _, serverName := range sortedKeys(m.connections) {
		names := make([]string, 0)
		for _, tool := range m.connections[serverName].Tools() {
			names = append(names, tool.Name)
		}
		if len(names) > 0 {
			parts = append(parts, fmt.Sprintf("  • %s: %s", serverName, strings.Join(names, ", ")))
		}
	}
	return strings.Join(parts, "\n")
}

// ServerCount 返回已连接服务器数量。
func (m *Manager) ServerCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.connections)
}

// ToolCount 返回过滤后实际注册的工具总数。
func (m *Manager) ToolCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.toolCountLocked()
}

// PromptCount 返回已注册 Prompt 总数。
func (m *Manager) PromptCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.promptToServer)
}

// ResourceCount 返回已注册 Resource 总数。
func (m *Manager) ResourceCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.resourceToServer)
}

// StatusSnapshot 返回可跨线程读取的纯数据连接状态快照。
//
// 对应 Python 版 get_status_snapshot。
// ToolStatusEntry 是 MCP 工具在状态快照里的条目。
//
// 目的是让运维**看得见权限键** ✓ —— 模型调的是**可达名**（可能是裸名 ✓），
// 而权限登记用的是**完整名** ✓ ⇒ 两者不是同一个名字 ⇒ 必须显式展示 ✓
// （否则运维照着可达名登记 ⇒ 登记了却不生效 ✗）。
type ToolStatusEntry struct {
	// Server 是所属服务器名。
	Server string `json:"server"`
	// Name 是**模型看到的可达名**（通常是裸名 ✓，同名冲突时是带前缀的兜底名 ✓）。
	Name string `json:"name"`
	// ToolName 是**原始**工具名（服务器侧的名字 ✓）。
	ToolName string `json:"tool_name"`
	// AuthzKey 是**权限判定键**：完整名 `<server>__<tool>` ✓。
	// 登记权限时用这个键 ✓（不是可达名 ✓）。
	AuthzKey string `json:"authz_key"`
}

// ServerStatus 是单个 MCP 服务器的连接状态快照。
type ServerStatus struct {
	Name            string `json:"name"`
	Transport       string `json:"transport"`
	Connected       bool   `json:"connected"`
	ProtocolVersion string `json:"protocol_version"`
	ToolCount       int    `json:"tool_count"`
	Error           string `json:"error"`
	// Tools 列出该服务器已注册的工具（含**权限键** ✓）。
	Tools []ToolStatusEntry `json:"tools,omitempty"`
}

// Status 是 MCP 整体状态快照。
type Status struct {
	Initialized bool           `json:"initialized"`
	ServerCount int            `json:"server_count"`
	ToolCount   int            `json:"tool_count"`
	Servers     []ServerStatus `json:"servers"`
}

// GetStatusSnapshot 生成状态快照。
func (m *Manager) GetStatusSnapshot() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()

	// 服务器名集合：配置中的 + 实际连接的（后者覆盖测试/动态注册场景）。
	names := make([]string, 0, len(m.serverConfigs)+len(m.connections))
	seen := map[string]struct{}{}
	for name := range m.serverConfigs {
		names = append(names, name)
		seen[name] = struct{}{}
	}
	for name := range m.connections {
		if _, ok := seen[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	servers := make([]ServerStatus, 0, len(names))
	for _, name := range names {
		cfg, hasCfg := m.serverConfigs[name]
		conn := m.connections[name]
		transport := cfg.Transport
		if conn != nil {
			transport = conn.Config().Transport
		}
		item := ServerStatus{Name: name, Transport: transport}
		if conn != nil && conn.IsConnected() {
			item.Connected = true
			item.ProtocolVersion = conn.ProtocolVersion()
			item.Error = conn.LastError()
			item.Tools = m.serverToolStatusLocked(name)
			// conn.Tools() 是过滤前的服务器原始清单；状态计数必须与
			// 实际注册并展示给运维的工具集合一致。
			item.ToolCount = len(item.Tools)
		} else if hasCfg {
			item.Error = m.connectionErrors[name]
			// 连接曾经建立成功但中途断开：连接错误表里没有记录，
			// 改报连接自己的 LastError（例如「MCP 连接已断开」）。
			if item.Error == "" && conn != nil {
				item.Error = conn.LastError()
			}
		}
		servers = append(servers, item)
	}
	return Status{
		Initialized: true,
		ServerCount: len(m.connections),
		ToolCount:   m.toolCountLocked(),
		Servers:     servers,
	}
}

func (m *Manager) toolCountLocked() int {
	total := 0
	for name, conn := range m.connections {
		// 已断开的服务器不贡献工具数（与 ToolSpecs / 状态清单口径一致）。
		if conn == nil || !conn.IsConnected() {
			continue
		}
		// serverToolNames 只包含通过 include/exclude 并完成注册的工具；
		// 它与 serverToolStatusLocked 使用同一份来源，避免计数和清单漂移。
		total += len(m.serverToolNames[name])
	}
	return total
}

// ToolConnected 报告某个可达工具名所属的 MCP 服务器当前是否在线。
//
// 用途：调用方（MCPBridge / 状态与桥接层）在真正调用前判断工具是否
// 仍可用；连接已断开时给出明确的「暂不可用」，并可从 deferred 目录
// 中过滤掉陈旧条目。未登记的可达名按不在线处理（fail closed）。
func (m *Manager) ToolConnected(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	serverName, ok := m.toolToServer[name]
	if !ok {
		return false
	}
	conn := m.connections[serverName]
	return conn != nil && conn.IsConnected()
}

// serverToolStatusLocked 列出某个服务器已注册的工具（含**权限键** ✓）。
//
// 调用方需持有锁 ✓。
func (m *Manager) serverToolStatusLocked(serverName string) []ToolStatusEntry {
	names := m.serverToolNames[serverName]
	if len(names) == 0 {
		return nil
	}
	out := make([]ToolStatusEntry, 0, len(names))
	for original, reachable := range names {
		out = append(out, ToolStatusEntry{
			Server:   serverName,
			Name:     reachable,
			ToolName: original,
			AuthzKey: BuildPrefixedToolName(serverName, original),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AuthzKey < out[j].AuthzKey })
	return out
}

// AddStatusChangeListener 注册状态变化监听器（供 service 层刷新快照）。
func (m *Manager) AddStatusChangeListener(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statusListeners = append(m.statusListeners, fn)
}

// Close 关闭所有 MCP 服务器连接。
func (m *Manager) Close() error {
	m.mu.Lock()
	conns := make([]*Connection, 0, len(m.connections))
	for _, conn := range m.connections {
		conns = append(conns, conn)
	}
	m.connections = map[string]*Connection{}
	m.connectionErrors = map[string]string{}
	m.serverConfigs = map[string]ServerRuntimeConfig{}
	m.toolToServer = map[string]string{}
	m.serverToolNames = map[string]map[string]string{}
	m.promptToServer = map[string]string{}
	m.resourceToServer = map[string]string{}
	m.resourceTemplateToServer = map[string]string{}
	m.mu.Unlock()

	var firstErr error
	for _, conn := range conns {
		if err := conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// sortedKeys 返回 map 的有序键列表。
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
