// 组件注册中心与组件查询服务的单元测试（含权限判定）。
package runtime

import (
	"testing"

	"github.com/maibot/maibot/internal/config"
	"github.com/stretchr/testify/require"
)

// TestBuildComponentEntryValidation 验证按组件类型校验声明。
func TestBuildComponentEntryValidation(t *testing.T) {
	// 非法组件类型。
	_, err := BuildComponentEntry("x", "UNKNOWN", "p.plugin", nil, "", nil)
	require.Error(t, err)
	var regErr *ComponentRegistrationError
	require.ErrorAs(t, err, &regErr)
	require.Contains(t, regErr.Error(), "组件类型")

	// 空组件名。
	_, err = BuildComponentEntry("  ", "TOOL", "p.plugin", nil, "", nil)
	require.Error(t, err)

	// hook_handler 必须声明 hook 名称。
	_, err = BuildComponentEntry("h", "HOOK_HANDLER", "p.plugin", nil, "", nil)
	require.Error(t, err)
	// hook mode / order / error_policy 取值受限。
	_, err = BuildComponentEntry("h", "HOOK_HANDLER", "p.plugin",
		map[string]any{"hook": "x.y", "mode": "invalid"}, "", nil)
	require.Error(t, err)
	_, err = BuildComponentEntry("h", "HOOK_HANDLER", "p.plugin",
		map[string]any{"hook": "x.y", "order": "invalid"}, "", nil)
	require.Error(t, err)
	_, err = BuildComponentEntry("h", "HOOK_HANDLER", "p.plugin",
		map[string]any{"hook": "x.y", "error_policy": "invalid"}, "", nil)
	require.Error(t, err)

	// Tool 平台声明类型不合法。
	_, err = BuildComponentEntry("t", "TOOL", "p.plugin",
		map[string]any{"platforms": 123}, "", nil)
	require.Error(t, err)

	// 合法工具：默认描述、默认调用方法与平台归一化。
	entry, err := BuildComponentEntry("search", "tool", "p.plugin", map[string]any{
		"platforms":  []any{"QQ", " wx "},
		"parameters": map[string]any{"type": "string"},
	}, "group", []string{"sess-1", "  "})
	require.NoError(t, err)
	require.Equal(t, KindTool, entry.ComponentType)
	require.Equal(t, "p.plugin.search", entry.FullName)
	require.Equal(t, "group", entry.ChatScope)
	require.Equal(t, "工具 search", entry.Description)
	require.Equal(t, "plugin.invoke_tool", entry.InvokeMethod)
	require.Equal(t, map[string]bool{"qq": true, "wx": true}, entry.Platforms)
	require.Equal(t, map[string]bool{"sess-1": true}, entry.AllowedSession)
	require.True(t, entry.Enabled)
}

// TestComponentRegistryRegisterAndLookup 验证注册、查询、按类型过滤与替换语义。
func TestComponentRegistryRegisterAndLookup(t *testing.T) {
	registry := NewComponentRegistry()
	require.NoError(t, registry.RegisterComponent("hello", "COMMAND", "p.plugin",
		map[string]any{"description": "打招呼", "aliases": []any{"hi", "你好"}}, "all", nil))
	require.NoError(t, registry.RegisterComponent("search", "TOOL", "p.plugin",
		map[string]any{"description": "搜索"}, "all", nil))
	require.NoError(t, registry.RegisterComponent("old_action", "TOOL", "p.plugin",
		map[string]any{"legacy_component_type": "ACTION"}, "all", nil))
	require.NoError(t, registry.RegisterComponent("evt", "EVENT_HANDLER", "p.plugin",
		map[string]any{"event_type": "message.received", "weight": 5, "intercept_message": true}, "all", nil))

	// 全名查询。
	entry, ok := registry.GetComponent("p.plugin.search")
	require.True(t, ok)
	require.Equal(t, "搜索", entry.Description)
	_, ok = registry.GetComponent("p.plugin.missing")
	require.False(t, ok)

	// 按类型查询：TOOL 只返回非 Action 转换的条目。
	tools := registry.GetTools(true, "")
	require.Len(t, tools, 1)
	require.Equal(t, "p.plugin.search", tools[0].FullName)

	// ACTION 类型返回由旧 Action 转换而来的 TOOL 条目。
	actions := registry.GetComponentsByType(string(KindAction), true, "", nil, "", "")
	require.Len(t, actions, 1)
	require.Equal(t, "p.plugin.old_action", actions[0].FullName)
	require.True(t, actions[0].IsLegacyAction())

	// 命令文本匹配：正则优先，其次别名前缀。
	match := registry.FindCommandByText("hi 世界", "")
	require.NotNil(t, match)
	require.Equal(t, "p.plugin.hello", match.Entry.FullName)
	require.Nil(t, registry.FindCommandByText("无关文本", ""))

	// 事件处理器按 weight 降序。
	require.NoError(t, registry.RegisterComponent("evt2", "EVENT_HANDLER", "p.plugin",
		map[string]any{"event_type": "message.received", "weight": 9}, "all", nil))
	handlers := registry.GetEventHandlers("message.received", true, "")
	require.Len(t, handlers, 2)
	require.Equal(t, "p.plugin.evt2", handlers[0].FullName)
	require.True(t, handlers[1].InterceptMessage)

	// 统计信息：hello / search / old_action / evt / evt2 共 5 条。
	stats := registry.GetStats()
	require.Equal(t, 5, stats["total"])
	require.Equal(t, 1, stats["plugins"])
	require.Equal(t, 2, stats["tool"])

	// 同名组件覆盖（不重复累计）。
	require.NoError(t, registry.RegisterComponent("search", "TOOL", "p.plugin",
		map[string]any{"description": "新的搜索"}, "all", nil))
	entry, _ = registry.GetComponent("p.plugin.search")
	require.Equal(t, "新的搜索", entry.Description)
	require.Equal(t, 5, registry.GetStats()["total"])

	// 整个插件的组件批量替换与移除。
	n, err := registry.RegisterPluginComponents("p.plugin", []map[string]any{
		{"name": "only", "component_type": "COMMAND", "metadata": map[string]any{"description": "唯一"}},
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, 1, registry.GetStats()["total"])
	require.Equal(t, 1, registry.RemoveComponentsByPlugin("p.plugin"))
	require.Equal(t, 0, registry.GetStats()["total"])

	// 批量注册中任一组件非法时整体不生效。
	_, err = registry.RegisterPluginComponents("p.plugin", []map[string]any{
		{"name": "ok", "component_type": "COMMAND"},
		{"name": "bad", "component_type": "NOT_A_TYPE"},
	})
	require.Error(t, err)
	require.Equal(t, 0, registry.GetStats()["total"])
}

// TestComponentRegistryEnableFilters 验证聊天气泡范围、会话白名单与开关过滤。
func TestComponentRegistryEnableFilters(t *testing.T) {
	registry := NewComponentRegistry()
	groupOnly := &ComponentEntry{
		Name: "g", FullName: "p.g", ComponentType: KindCommand, PluginID: "p",
		Enabled: true, ChatScope: "group", AllowedSession: map[string]bool{},
	}
	privateOnly := &ComponentEntry{
		Name: "p", FullName: "p.p", ComponentType: KindCommand, PluginID: "p",
		Enabled: true, ChatScope: "private", AllowedSession: map[string]bool{},
	}
	group := true
	private := false
	require.True(t, registry.CheckComponentEnabled(groupOnly, "", &group, "", ""))
	require.False(t, registry.CheckComponentEnabled(groupOnly, "", &private, "", ""))
	require.True(t, registry.CheckComponentEnabled(privateOnly, "", &private, "", ""))
	require.False(t, registry.CheckComponentEnabled(privateOnly, "", &group, "", ""))

	// 全局禁用后不可用。
	require.NoError(t, registry.RegisterComponent("tool", "TOOL", "p.plugin", map[string]any{}, "all", nil))
	require.True(t, registry.ToggleComponentStatus("p.plugin.tool", false, ""))
	require.Empty(t, registry.GetTools(true, ""))
	require.Len(t, registry.GetTools(false, ""), 1)
	require.False(t, registry.ToggleComponentStatus("p.plugin.missing", false, ""))

	// 会话级禁用只影响该会话。
	require.True(t, registry.ToggleComponentStatus("p.plugin.tool", true, ""))     // 恢复全局
	require.True(t, registry.ToggleComponentStatus("p.plugin.tool", false, "s-1")) // 仅 s-1 禁用
	entry, _ := registry.GetComponent("p.plugin.tool")
	// AllowedSession 含 "!disabled:s-1" 时，其它会话不受影响（s-2 命中白名单需显式放行，
	// 这里仅验证 s-1 被禁用而组件仍处于 Enabled 状态）。
	require.False(t, registry.CheckComponentEnabled(entry, "s-1", nil, "", ""))
	require.True(t, entry.Enabled)
	require.True(t, registry.ToggleComponentStatus("p.plugin.tool", true, "s-1")) // 解除会话禁用
	require.True(t, registry.CheckComponentEnabled(entry, "s-1", nil, "", ""))

	// 插件级批量开关。
	require.NoError(t, registry.RegisterComponent("tool2", "TOOL", "p.plugin", map[string]any{}, "all", nil))
	require.Equal(t, 2, registry.TogglePluginStatus("p.plugin", false, ""))
	require.Empty(t, registry.GetTools(true, ""))
}

// TestComponentQueryPermission 验证命令与插件管理权限判定。
func TestComponentQueryPermission(t *testing.T) {
	registry := NewComponentRegistry()
	require.NoError(t, registry.RegisterComponent("admin", "COMMAND", "p.plugin",
		map[string]any{"description": "管理命令", "permission": "operator", "aliases": []any{"admin"}},
		"all", nil))
	require.NoError(t, registry.RegisterComponent("public", "COMMAND", "p.plugin",
		map[string]any{"description": "公开命令", "aliases": []any{"public"}}, "all", nil))

	// 配置：只有 qq:alice 是操作员；secret 命令按用户/会话授权。
	cfg := config.PluginConfig{
		Permission:             []string{"QQ:alice", " invalid-without-colon ", "wx:bob"},
		SilentPermissionDenied: true,
		DisabledCommands:       []string{"p.plugin.public"},
		CommandPermissions: map[string]config.CommandPermissionConfig{
			"p.plugin.admin": {AllowUsers: []string{"qq:carol"}, AllowChats: []string{"sess-42"}},
		},
	}
	service := NewComponentQueryService(
		[]SupervisorGroup{{GroupName: GroupBuiltin, Registry: registry}},
		func() config.PluginConfig { return cfg },
	)

	// 查询命令元信息。
	commands := service.GetCommands()
	require.Len(t, commands, 2)
	require.Equal(t, "operator", commands["p.plugin.admin"].Permission)
	require.Equal(t, []string{"admin"}, commands["p.plugin.admin"].Aliases)

	// 公开命令无需权限。
	info, _, matched := service.FindCommand("public", "sess-1")
	require.True(t, matched)
	allowed, silent := service.CheckCommandPermission(info, "qq", "nobody", "sess-1", true)
	require.False(t, allowed)
	require.True(t, silent)

	// 公开命令在 disabled_commands 之外时对任意用户放行。
	cfg = config.PluginConfig{
		Permission:             cfg.Permission,
		SilentPermissionDenied: true,
		CommandPermissions:     cfg.CommandPermissions,
		DisabledCommands:       []string{"p.plugin.other"},
	}
	allowed, silent = service.CheckCommandPermission(info, "qq", "nobody", "sess-1", false)
	require.True(t, allowed)
	require.False(t, silent)

	// 被停用的命令静默拒绝。
	info, _, _ = service.FindCommand("admin", "sess-1")
	cfg = config.PluginConfig{
		Permission:             cfg.Permission,
		SilentPermissionDenied: true,
		CommandPermissions:     cfg.CommandPermissions,
		DisabledCommands:       []string{"p.plugin.admin"},
	}
	allowed, silent = service.CheckCommandPermission(info, "qq", "alice", "sess-1", true)
	require.False(t, allowed)
	require.True(t, silent)

	// 操作员命令：普通用户被拒绝（按配置静默拒绝）。
	cfg = config.PluginConfig{
		Permission:             []string{"QQ:alice", "wx:bob"},
		SilentPermissionDenied: true,
		CommandPermissions: map[string]config.CommandPermissionConfig{
			"p.plugin.admin": {AllowUsers: []string{"qq:carol"}, AllowChats: []string{"sess-42"}},
		},
	}
	info, _, _ = service.FindCommand("admin", "sess-1")
	allowed, silent = service.CheckCommandPermission(info, "qq", "nobody", "sess-1", false)
	require.False(t, allowed)
	require.True(t, silent)

	// 白名单用户、白名单会话、操作员与本地操作者均放行。
	for _, tc := range []struct {
		name     string
		platform string
		userID   string
		session  string
		local    bool
	}{
		{"配置白名单用户", "qq", "carol", "", false},
		{"配置白名单会话", "qq", "nobody", "sess-42", false},
		{"操作员", "qq", "alice", "", false},
		{"本地操作者", "qq", "nobody", "", true},
	} {
		allowed, silent := service.CheckCommandPermission(info, tc.platform, tc.userID, tc.session, tc.local)
		require.True(t, allowed, tc.name)
		require.False(t, silent, tc.name)
	}

	// 插件转发的调用一律无权限。
	require.False(t, HasPluginManagementPermission("qq", "alice", cfg.Permission, true, true))
	require.False(t, HasCommandPermission("p.plugin.admin", "qq", "alice", "", cfg.Permission, cfg.CommandPermissions, true, true))

	// 无冒号的权限条目被忽略。
	require.False(t, HasPluginManagementPermission("qq", "nocolon", []string{"invalid-without-colon"}, false, false))
	// 平台前缀大小写不敏感，user_id 保持原样。
	require.True(t, HasPluginManagementPermission("QQ", "alice", cfg.Permission, false, false))
	require.False(t, HasPluginManagementPermission("qq", "Alice", cfg.Permission, false, false))

	// 工具查询与 LLM 定义。
	require.NoError(t, registry.RegisterComponent("search", "TOOL", "p.plugin",
		map[string]any{"description": "搜索"}, "all", nil))
	tools := service.GetTools()
	require.Len(t, tools, 1)
	defs := service.LLMToolDefinitions()
	require.Len(t, defs, 1)
	require.Equal(t, "p.plugin.search", defs[0]["name"])
	_, ok := service.GetTool("p.plugin.search")
	require.True(t, ok)

	// 非 Action 转换的工具不作为 Action 暴露。
	_, ok = service.GetAction("p.plugin.search")
	require.False(t, ok)
}
