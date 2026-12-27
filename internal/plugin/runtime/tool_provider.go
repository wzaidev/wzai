// Package runtime 插件运行时工具 Provider。
//
// 对应 Python 版 plugin_runtime/tool_provider.py：
// 把插件 Tool（含旧 Action 兼容）暴露为统一工具声明与调用入口。
package runtime

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
)

// ToolSpec 是暴露给 LLM 的工具声明。
type ToolSpec struct {
	// Name 是工具全名（plugin_id.tool_name）。
	Name string
	// Description 是工具描述。
	Description string
	// Parameters 是参数 JSON Schema。
	Parameters map[string]any
	// PluginID 是所属插件。
	PluginID string
	// InvokeMethod 是调用方法名。
	InvokeMethod string
	// Enabled 是否启用。
	Enabled bool
}

// ToolProviderSource 是工具 Provider 的数据来源：
// 给定 groups 与会话上下文，返回可用的工具条目。
type ToolProviderSource struct {
	Groups []SupervisorGroup
}

// ListTools 列出当前可用工具声明（按名称排序）。
func (s *ToolProviderSource) ListTools(sessionID string) []ToolSpec {
	out := []ToolSpec{}
	for _, group := range s.Groups {
		for _, entry := range group.Registry.GetTools(true, sessionID) {
			out = append(out, ToolSpec{
				Name:         entry.FullName,
				Description:  entry.Description,
				Parameters:   ToolParametersSchema(entry),
				PluginID:     entry.PluginID,
				InvokeMethod: entry.InvokeMethod,
				Enabled:      entry.Enabled,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ToolParametersSchema 归一化工具条目的对象级参数 Schema
// （对应 Python 版 ToolEntry._get_parameters_schema）。
func ToolParametersSchema(entry *ComponentEntry) map[string]any {
	if entry.ParametersRaw != nil {
		if entry.ParametersRaw["type"] == "object" {
			return entry.ParametersRaw
		}
		if _, ok := entry.ParametersRaw["properties"]; ok {
			return entry.ParametersRaw
		}
		// 顶层属性映射：bool 值 required 移到 required 数组。
		props := map[string]any{}
		required := []string{}
		for k, v := range entry.ParametersRaw {
			vm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			item := deepCopyMap(vm)
			if req, ok := item["required"].(bool); ok {
				delete(item, "required")
				if req {
					required = append(required, k)
				}
			}
			props[k] = item
		}
		schema := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

// InvokeTool 调用一个插件工具；返回工具执行结果 payload。
func (s *ToolProviderSource) InvokeTool(ctx context.Context, pluginID, toolName string, args map[string]any, timeoutMS int) (map[string]any, error) {
	for _, group := range s.Groups {
		entry, ok := group.Registry.GetComponent(pluginID + "." + toolName)
		if !ok || entry.ComponentType != KindTool {
			continue
		}
		if !group.Registry.CheckComponentEnabled(entry, "", nil, "", "") {
			return nil, NewRPCError(CodeCapabilityDenied, "工具未启用: "+pluginID+"."+toolName, nil)
		}
		payload, err := group.Invoke(ctx, pluginID, toolName, map[string]any{"args": args}, timeoutMS)
		if err != nil {
			return nil, err
		}
		return payload, nil
	}
	return nil, NewRPCError(CodePluginNotFound, fmt.Sprintf("工具不存在: %s.%s", pluginID, toolName), nil)
}

// LLMToolDefinitions 返回 OpenAI function-calling 风格的工具定义。
func (s *ToolProviderSource) LLMToolDefinitions(sessionID string) []map[string]any {
	defs := []map[string]any{}
	for _, tool := range s.ListTools(sessionID) {
		def := map[string]any{
			"name":        tool.Name,
			"description": tool.Description,
		}
		if len(tool.Parameters) > 0 {
			def["parameters"] = tool.Parameters
		}
		defs = append(defs, def)
	}
	return defs
}

// HasTool 判断某个工具名是不是本来源的插件工具。
//
// 用途：宿主在**调用**一个工具之前，需要先判断"它属于哪一类来源"
// （插件工具走插件自己的执行器 + authz；MCP 工具走 MCP 桥接 + 信任闸门），
// 靠名字猜是不可靠的（MCP 工具名里也可能有点号）⇒ 一律查来源 ✓。
func (s *ToolProviderSource) HasTool(name string) bool {
	if s == nil || name == "" {
		return false
	}
	for _, group := range s.Groups {
		entry, ok := group.Registry.GetComponent(name)
		if ok && entry.ComponentType == KindTool {
			return true
		}
	}
	return false
}

// SplitToolName 拆解插件工具全名 "plugin_id.tool_name"。
//
// 工具名里的点号只出现在 plugin_id 与 tool_name 之间 ⇒ 按**第一个**点拆 ✓
// （工具名本身允许含点号）。
func SplitToolName(name string) (pluginID, toolName string, ok bool) {
	name = strings.TrimSpace(name)
	idx := strings.Index(name, ".")
	if idx <= 0 || idx >= len(name)-1 {
		return "", "", false
	}
	return name[:idx], name[idx+1:], true
}

// ToolProviderResolver 返回进程级的"当前插件工具来源"。
//
// 为什么是进程级：插件运行时管理器本身就是**进程级**的（一个进程一个），
// 而工具声明是**会话级**的（按 sessionID 过滤）⇒ 这里只暴露"取当前来源"的
// 入口，具体工具清单仍按会话解析 ✓。
type ToolProviderResolver func() *ToolProviderSource

// activeProvider 保存进程级的插件工具来源解析器。
var activeProvider atomic.Value // ToolProviderResolver

// SetActiveToolProviderResolver 设置进程级的插件工具来源（传 nil 表示清除）。
//
// 由 PluginRuntimeManager 在装载插件时设置 ✓ —— 这样宿主（maisaka）不需要
// 持有插件运行时的引用就能拿到插件工具 ✓。
func SetActiveToolProviderResolver(fn ToolProviderResolver) {
	if fn == nil {
		// atomic.Value 不能存 nil 接口 ⇒ 存一个 typed nil 函数 ✓。
		activeProvider.Store(ToolProviderResolver(nil))
		return
	}
	activeProvider.Store(fn)
}

// ActiveToolProvider 返回当前进程生效的插件工具来源（nil = 没有插件工具）。
func ActiveToolProvider() *ToolProviderSource {
	resolver, _ := activeProvider.Load().(ToolProviderResolver)
	if resolver == nil {
		return nil
	}
	return resolver()
}
