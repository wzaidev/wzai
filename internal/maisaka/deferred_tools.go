package maisaka

// 本文件实现 deferred 工具目录与显式调用。
//
// 为什么需要：MCP 工具与**插件工具**都来自外部（第三方 MCP 服务器 / 第三方插件），
// 数量不可控 —— 全部塞进 prompt 会把工具定义块撑大（工具定义在 prompt 的最前面，
// 每多一个工具就击穿一次缓存前缀 ✓）。所以它们**默认不进 prompt**，
// 只作为**可检索目录**暴露：
//
//	模型 → tool_search(关键词) → 拿到"可调用的名字 + 参数说明"
//	     → tool_call(名字, 参数) → 真正执行
//
// 这与 Hermes 的做法一致（tools/tool_search.py:150-162：MCP 工具与插件工具
// 默认可延迟，核心工具永不延迟；tools/tool_search_catalog.py:18-21：
// search / describe / call 三件套桥接）。
// 我们把 describe 折进了 search 的结果里（少一次往返，模型拿到的信息一样）。
//
// 执行路径按**来源**分流，权限一律不绕过：
//   - MCP 工具 → MCP 桥接（信任闸门 + 人工授权）；
//   - 插件工具 → 插件自己的执行器（生命周期 / 沙箱 / 启用状态都在那边 ✓）
//     并且**先过 authz** ✓ —— 插件工具以前根本不在工具面，也就从来没走过
//     authz；接进来时必须补上，否则等于开了个后门 ✗。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/maisaka/tools"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// pluginToolTimeoutMS 是插件工具调用的超时上限（毫秒）。
//
// 与插件运行时的默认 Hook 超时同量级（DefaultHookTimeoutMS）✓。
const pluginToolTimeoutMS = 60_000

// syncDeferredCatalog 用当前会话的外部工具快照替换 deferred 注册表。
//
// 同步是双向的：新工具会登记，消失或声明变非法的旧工具也会注销。否则插件
// 热卸载/按会话停用后，tool_search 仍会返回陈旧 schema，tool_call 也会继续
// 接受这个旧目录项。内置 deferred 与外部工具共用同一快照；外部来源全部消失时，
// 只移除外来源条目，不会误删仍可用的内置工具。
func (rt *Runtime) syncDeferredCatalog(ctx context.Context) {
	bridge := rt.mcpBridgeSnapshot()
	source := pluginruntime.ActiveToolProvider()
	// 内置 deferred 工具也必须进入同一份快照；否则 VisibilityDeferred 只会让
	// 它从 prompt 消失，却没有任何检索/调用入口。显式 defer 名单在这里生效。
	specs := make([]tools.Spec, 0, 8)
	specs = append(specs, selectedBuiltinDeferredSpecs(rt.opts.DeferTools)...)
	if bridge != nil {
		specs = append(specs, bridge.DeferredSpecs(ctx)...)
	}
	if source != nil {
		specs = append(specs, pluginDeferredSpecs(source, rt.opts.SessionID)...)
	}

	rt.mu.RLock()
	registry := rt.toolRegistry
	rt.mu.RUnlock()
	if registry == nil {
		if len(specs) == 0 {
			return
		}
		registry = rt.deferredRegistry()
	}
	if registry == nil {
		return
	}
	for _, err := range registry.Sync(specs) {
		// 单条声明非法只移除该条（含同名旧声明），其他有效工具仍可使用。
		rt.log.Warnf("外部工具未进入 deferred 目录：%v", err)
	}
}

// builtinDeferSelection 返回显式名单是否配置及选中的内置工具。
// nil = 未配置（保留 curated 默认）；非 nil slice = Hermes 的显式整体替换。
// 桥接工具一律不进入选择结果。
func builtinDeferSelection(deferTools []string) (bool, map[string]struct{}) {
	if deferTools == nil {
		return false, nil
	}
	selected := make(map[string]struct{}, len(deferTools))
	for _, name := range deferTools {
		switch name {
		case "", "tool_search", "tool_call":
			continue
		}
		selected[name] = struct{}{}
	}
	return true, selected
}

// selectedBuiltinDeferredSpecs 应用 tools.tool_search.defer 对内置工具的选择。
func selectedBuiltinDeferredSpecs(deferTools []string) []tools.Spec {
	catalog := tools.CatalogConfig{
		UseNewSendLogic:    true,
		PlannerSubagent:    true,
		ToolResultCondense: true,
		EnableReplyAt:      true,
		GroupQuoteEnabled:  true,
	}
	deferConfigured, selected := builtinDeferSelection(deferTools)
	out := make([]tools.Spec, 0, 1)
	for _, entry := range tools.AllEntries(catalog) {
		if entry.Name == "tool_search" || entry.Name == "tool_call" {
			continue
		}
		// 未配置时保持 curated 默认；配置为空/名单时必须显式点名才进入目录。
		deferred := entry.Visibility == tools.VisibilityDeferred
		if deferConfigured {
			_, deferred = selected[entry.Name]
		}
		if !deferred || !tools.IsEnabledByConfig(entry.Name, catalog) {
			continue
		}
		spec := entry.BuildSpec()
		// 显式选中的核心工具常把 Visibility 写成 visible；defer 语义必须
		// 覆盖这个声明，否则它仍会直接进 prompt。
		spec.Visibility = tools.VisibilityDeferred
		out = append(out, spec)
	}
	return out
}

// pluginDeferredSpecs 把插件工具转成 deferred 目录项。
//
// 插件工具与 MCP 工具**同一类**：默认不进 prompt、只可检索 ✓
// （Hermes：tools/tool_search.py:150-162）。
func pluginDeferredSpecs(source *pluginruntime.ToolProviderSource, sessionID string) []tools.Spec {
	if source == nil {
		return nil
	}
	declared := source.ListTools(sessionID)
	out := make([]tools.Spec, 0, len(declared))
	for _, tool := range declared {
		if !tool.Enabled {
			continue
		}
		out = append(out, tools.Spec{
			Name:         tool.Name,
			Description:  tool.Description,
			Parameters:   tool.Parameters,
			Stage:        tools.StageAction,
			Visibility:   tools.VisibilityDeferred,
			ProviderName: "plugin",
			ProviderType: "plugin",
		})
	}
	return out
}

// deferredRegistry 返回 deferred 注册表；没有时按需创建。
//
// 有外部工具来源 ⇒ 就有 deferred 来源 ⇒ 注册表必须存在，
// 否则 tool_search 不会出现在模型清单里，外部工具就永远调不到 ✗。
func (rt *Runtime) deferredRegistry() *tools.ToolRegistry {
	rt.mu.RLock()
	registry := rt.toolRegistry
	rt.mu.RUnlock()
	if registry != nil {
		return registry
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.toolRegistry == nil {
		rt.toolRegistry = tools.NewToolRegistry()
	}
	return rt.toolRegistry
}

// InvokeDeferredTool 实现 tools.DeferredToolInvoker：执行一个 deferred 工具。
//
// 按来源分流：
//   - 插件工具 → 插件自己的执行器（并先过 authz ✓）；
//   - MCP 工具 → MCP 桥接（判定键换成**完整名** ✓）；
//   - 其它 → 既有统一执行出口 executeBuiltinTool —— authz 判定、
//     人工授权、凭据脱敏、错误回灌格式全部沿用同一套口径 ✓。
func (rt *Runtime) InvokeDeferredTool(ctx context.Context, name string, args map[string]any) string {
	if ctx == nil {
		ctx = context.Background()
	}
	// 按目录快照分流，而不是按当前进程来源名优先级猜。
	// 这样同名 MCP/插件不会让“检索到 MCP schema、执行到插件”这种不一致发生。
	if providerType, ok := rt.deferredProviderType(name); ok {
		switch providerType {
		case "plugin":
			// ⚠️ **插件结果也要截断** ✓ —— 插件可以回任意大的内容 ✓ ⇒
			// 不截断的话一次调用就能把上下文撑爆 ✗（与 MCP / 内置工具同口径 ✓）。
			return TruncateToolOutput(rt.invokePluginTool(ctx, name, args))
		case "mcp":
			// MCP 工具**单独走一条路**：authz 判定键要用**完整名**（server__tool），
			// 不能用可达名（默认是裸名 ⇒ 与内置工具撞名字空间 ⇒ 继承别人的权限级别 ✗）。
			return TruncateToolOutput(rt.invokeMCPTool(ctx, name, args))
		default:
			return rt.executeBuiltinTool(ctx, name, args)
		}
	}
	if rt.isPluginTool(name) {
		// ⚠️ **插件结果也要截断** ✓ —— 插件可以回任意大的内容 ✓ ⇒
		// 不截断的话一次调用就能把上下文撑爆 ✗（与 MCP / 内置工具同口径 ✓）。
		return TruncateToolOutput(rt.invokePluginTool(ctx, name, args))
	}
	// MCP 工具**单独走一条路**：authz 判定键要用**完整名**（server__tool），
	// 不能用可达名（默认是裸名 ⇒ 与内置工具撞名字空间 ⇒ 继承别人的权限级别 ✗）。
	if bridge := rt.mcpBridgeSnapshot(); bridge != nil && bridge.IsMCPTool(name) {
		return TruncateToolOutput(rt.invokeMCPTool(ctx, name, args))
	}
	return rt.executeBuiltinTool(ctx, name, args)
}

// invokeMCPTool 调用 MCP 工具：authz 按**完整名**判定，其余口径不变。
//
// ⚠️ 与主路径（executeBuiltinTool）的差别只有一处：**判定键**。
// 主路径按可达名判定 ⇒ 一个叫 `reply` 的 MCP 工具会去查内置 `reply` 的级别 ⇒
// 继承了内置工具的权限 ✗✗；这里改成 `server__reply` ⇒ 两个名字空间分开 ✓。
//
// 开放/拒绝的口径保持不变：MCP 工具**未登记仍然开放** ✓（它有信任闸门兜底 ✓），
// 但登记之后**只对完整名生效** ✓（操作员登记 `server__tool` 即可精确管控 ✓）。
func (rt *Runtime) invokeMCPTool(ctx context.Context, name string, args map[string]any) string {
	bridge := rt.mcpBridgeSnapshot()
	if bridge == nil {
		return fmt.Sprintf("工具 %s 执行失败：MCP 桥接不可用。", name)
	}
	authzKey := bridge.AuthzKey(name)
	if policy := rt.currentPolicy(); policy != nil {
		if err := policy.Check(rt.currentPrincipal(), authzKey); err != nil {
			return fmt.Sprintf("工具 %s 被拒绝：%v。（如需使用该能力，请让会话操作员执行，或说明你的需求由操作员确认。）",
				name, err)
		}
	}
	return bridge.Execute(ctx, name, args)
}

// isPluginTool 判断工具名是不是插件工具（查来源，不靠名字猜 ✓）。
func (rt *Runtime) isPluginTool(name string) bool {
	source := pluginruntime.ActiveToolProvider()
	if source == nil {
		return false
	}
	return source.HasTool(name)
}

// deferredProviderType 返回目录快照中声明的 provider 类型。
// 目录声明优先于来源进程的“我记得有这个工具”判断。
func (rt *Runtime) deferredProviderType(name string) (string, bool) {
	rt.mu.RLock()
	registry := rt.toolRegistry
	rt.mu.RUnlock()
	if registry == nil {
		return "", false
	}
	spec, ok := registry.Get(name)
	if !ok {
		return "", false
	}
	return spec.ProviderType, true
}

// invokePluginTool 调用插件工具：先过 authz，再走插件自己的执行器。
//
// ⚠️ authz 这一步是**新补的**：插件工具以前根本不在工具面 ⇒ 从来没走过权限判定；
// 现在它们能被模型调用了，就必须和别的工具一样被判定，否则等于开了个后门 ✗。
//
// 执行走 ToolProviderSource.InvokeTool —— 它会检查工具是否启用、
// 并经由插件组的调用通道真正打到插件（生命周期 / 沙箱都在那边 ✓）。
func (rt *Runtime) invokePluginTool(ctx context.Context, name string, args map[string]any) string {
	source := pluginruntime.ActiveToolProvider()
	if source == nil {
		return fmt.Sprintf("工具 %s 执行失败：插件运行时未提供工具来源。", name)
	}
	if policy := rt.currentPolicy(); policy != nil {
		// ⚠️ 插件工具**必须显式登记**（与内置工具的「未登记默认开放」**故意不同** ✓）——
		// 插件是**第三方代码** ✓ ⇒ 漏登记就等于把它对所有人开放 ✗；
		// 内置工具能承受「默认开放」，是因为它们**是我们自己写的** ✓。
		if !policy.IsToolRegistered(name) {
			return fmt.Sprintf(
				"工具 %s 被拒绝：插件工具未在权限表中登记（请让操作员把它加进工具权限表后再用）。", name)
		}
		if err := policy.Check(rt.currentPrincipal(), name); err != nil {
			return fmt.Sprintf("工具 %s 被拒绝：%v。（如需使用该能力，请让会话操作员执行，或说明你的需求由操作员确认。）",
				name, err)
		}
	}
	pluginID, toolName, ok := pluginruntime.SplitToolName(name)
	if !ok {
		return fmt.Sprintf("工具 %s 执行失败：插件工具名格式不正确（应为 plugin_id.tool_name）。", name)
	}
	payload, err := source.InvokeTool(ctx, pluginID, toolName, args, pluginToolTimeoutMS)
	if err != nil {
		return fmt.Sprintf("工具 %s 执行失败：%v", name, err)
	}
	return formatPluginToolResult(name, payload)
}

// formatPluginToolResult 把插件返回的 payload 转成回灌给模型的文本。
//
// ⚠️ **必须脱敏** ✓ —— 插件的返回值会**原样**进模型上下文 ✓ ⇒
// 插件回一个凭据 ⇒ 凭据就进了上下文 ✗✗
// （对齐 Hermes「产出离开子进程前必须脱敏」✓ —— 见 §163 ✓）。
func formatPluginToolResult(name string, payload map[string]any) string {
	if len(payload) == 0 {
		return fmt.Sprintf("工具 %s 执行完成（没有返回内容）。", name)
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return contracts.RedactSensitive(strings.TrimSpace(fmt.Sprintf("%v", payload)))
	}
	return contracts.RedactSensitive(string(raw))
}
