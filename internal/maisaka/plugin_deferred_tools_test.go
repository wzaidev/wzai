package maisaka

// 本文件验证插件工具走 deferred 目录的端到端闭环：
//
//  1. 插件工具**不在**默认工具面里（与 MCP 工具同口径：默认不进 prompt），
//     但通过 tool_search **搜得到**，而且搜到之后**真的调得动**
//     （搜 → 调 → 拿到插件的返回值）；
//  2. 插件工具被调用时**确实经过了 authz 判定** —— 未授权被拒、授权放行，
//     且被拒时请求**没有**到达插件。
//
// 第 2 条是**防后门**的测试：插件工具以前根本不在工具面 ⇒ 从来没走过 authz；
// 把它接进模型可调用范围时，必须补上权限判定。

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/llm"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// pluginToolFixture 是一个插件工具的测试夹具。
type pluginToolFixture struct {
	// name 是插件内的工具名（全名是 "demo." + name）。
	name string
	// description 是工具描述。
	description string
	// params 是参数 schema。
	params map[string]any
	// result 是插件被调用时返回的 payload。
	result map[string]any
}

// newPluginToolSource 造一个内存里的插件工具来源（不真的起插件进程 ✓）。
//
// 返回值：来源 + 被调用过的工具名列表（用于断言"请求真的到了插件" ✓）。
func newPluginToolSource(t *testing.T, fixtures []pluginToolFixture) (*pluginruntime.ToolProviderSource, *[]string) {
	t.Helper()
	registry := pluginruntime.NewComponentRegistry()
	for _, f := range fixtures {
		metadata := map[string]any{"description": f.description}
		if len(f.params) > 0 {
			metadata["parameters_raw"] = f.params
		}
		require.NoError(t, registry.RegisterComponent(f.name, string(pluginruntime.KindTool), "demo", metadata, "", nil))
	}
	invoked := &[]string{}
	group := pluginruntime.SupervisorGroup{
		GroupName: "third_party",
		Registry:  registry,
		// Invoke 就是插件组的调用通道 —— 宿主只经它打到插件 ✓。
		Invoke: func(_ context.Context, pluginID, componentName string, _ map[string]any, _ int) (map[string]any, error) {
			fullName := pluginID + "." + componentName
			*invoked = append(*invoked, fullName)
			for _, f := range fixtures {
				if "demo."+f.name == fullName {
					return f.result, nil
				}
			}
			return nil, fmt.Errorf("未知的插件工具: %s", fullName)
		},
	}
	return &pluginruntime.ToolProviderSource{Groups: []pluginruntime.SupervisorGroup{group}}, invoked
}

// pluginToolNames 返回工具清单里的工具名。
func pluginToolNames(specs []llm.ToolOption) map[string]bool {
	names := make(map[string]bool, len(specs))
	for _, spec := range specs {
		names[spec.Name] = true
	}
	return names
}

// TestPluginToolsAreDiscoverableAndInvokable 验证插件工具"可发现、可调用，
// 但默认不进 prompt"。
func TestPluginToolsAreDiscoverableAndInvokable(t *testing.T) {
	weatherParams := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"city": map[string]any{"type": "string", "description": "城市名"},
		},
		"required": []string{"city"},
	}
	cases := []struct {
		name     string
		fixtures []pluginToolFixture
		query    string
		wantTool string
		wantText string
	}{
		{
			name: "单个插件工具",
			fixtures: []pluginToolFixture{{
				name:        "weather",
				description: "查询指定城市的天气",
				params:      weatherParams,
				result:      map[string]any{"city": "北京", "temperature": 26},
			}},
			query:    "天气",
			wantTool: "demo.weather",
			wantText: "temperature",
		},
		{
			name: "多个插件工具（按名字搜）",
			fixtures: []pluginToolFixture{
				{
					name:        "weather",
					description: "查询指定城市的天气",
					params:      weatherParams,
					result:      map[string]any{"city": "北京", "temperature": 26},
				},
				{
					name:        "notes",
					description: "读取插件笔记",
					params:      map[string]any{"type": "object", "properties": map[string]any{}},
					result:      map[string]any{"notes": 3},
				},
			},
			query:    "notes",
			wantTool: "demo.notes",
			wantText: "notes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source, invoked := newPluginToolSource(t, tc.fixtures)
			defer pluginruntime.SetActiveToolProviderResolver(nil)
			pluginruntime.SetActiveToolProviderResolver(func() *pluginruntime.ToolProviderSource { return source })

			rt := NewRuntime(RuntimeOptions{SessionID: "session-plugin"})
			names := pluginToolNames(rt.allToolOptions())

			// 插件工具**不在**默认工具面里（与 MCP 工具同口径 ✓）。
			for _, f := range tc.fixtures {
				assert.False(t, names["demo."+f.name], "插件工具默认不进工具面（改走 deferred 目录）")
			}
			// 但检索与调用的入口必须在。
			assert.True(t, names["tool_search"], "有 deferred 来源时 tool_search 必须在工具面里")
			assert.True(t, names["tool_call"], "有 deferred 来源时 tool_call 必须在工具面里")

			ctx := context.Background()

			// tool_search 搜得到，并给出可调用的名字与参数说明。
			searchOut := rt.executeBuiltinTool(ctx, "tool_search", map[string]any{"query": tc.query})
			assert.Contains(t, searchOut, tc.wantTool, "tool_search 必须能搜到插件工具")
			assert.Contains(t, searchOut, "tool_call", "搜索结果要告诉模型用 tool_call 调用")

			// tool_call 真的调到它（端到端：搜 → 调 → 拿到插件的返回值）。
			callOut := rt.executeBuiltinTool(ctx, "tool_call", map[string]any{
				"name":      tc.wantTool,
				"arguments": map[string]any{"city": "北京"},
			})
			assert.Contains(t, callOut, tc.wantText, "tool_call 必须把插件的返回值回灌给模型")
			assert.Contains(t, *invoked, tc.wantTool, "请求必须真的到达插件")
		})
	}
}

// TestPluginToolInvocationPassesThroughAuthorization 验证插件工具调用**确实过了
// authz**（防后门 ✓）。
func TestPluginToolInvocationPassesThroughAuthorization(t *testing.T) {
	cases := []struct {
		name        string
		level       authz.ToolLevel
		operator    bool
		local       bool
		wantAllowed bool
	}{
		{name: "开放工具：普通用户可用", level: authz.LevelOpen, wantAllowed: true},
		{name: "操作员级工具：普通用户被拒", level: authz.LevelOperator, wantAllowed: false},
		{name: "操作员级工具：操作员可用", level: authz.LevelOperator, operator: true, wantAllowed: true},
		{name: "管理员级工具：普通用户被拒", level: authz.LevelAdmin, wantAllowed: false},
		{name: "管理员级工具：操作员被拒", level: authz.LevelAdmin, operator: true, wantAllowed: false},
		{name: "管理员级工具：本地管理员可用", level: authz.LevelAdmin, local: true, wantAllowed: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source, invoked := newPluginToolSource(t, []pluginToolFixture{{
				name:        "weather",
				description: "查询指定城市的天气",
				params:      map[string]any{"type": "object", "properties": map[string]any{}},
				result:      map[string]any{"temperature": 26},
			}})
			defer pluginruntime.SetActiveToolProviderResolver(nil)
			pluginruntime.SetActiveToolProviderResolver(func() *pluginruntime.ToolProviderSource { return source })

			policy := authz.NewPolicy()
			policy.SetToolLevel("demo.weather", tc.level)
			if tc.operator {
				policy.AddOperator("qq", "u1")
			}
			rt := NewRuntime(RuntimeOptions{SessionID: "session-authz"})
			rt.SetAuthzPolicy(policy)
			rt.UpdatePrincipal("qq", "u1", "session-authz", tc.local)

			out := rt.executeBuiltinTool(context.Background(), "tool_call", map[string]any{
				"name":      "demo.weather",
				"arguments": map[string]any{"city": "北京"},
			})

			if tc.wantAllowed {
				assert.Contains(t, out, "temperature", "授权后应当放行并拿到插件返回值")
				assert.Contains(t, *invoked, "demo.weather", "授权后请求必须到达插件")
				return
			}
			assert.Contains(t, out, "被拒绝", "未授权时必须被拒绝")
			assert.NotContains(t, *invoked, "demo.weather", "被拒绝的请求不得到达插件")
		})
	}
}
