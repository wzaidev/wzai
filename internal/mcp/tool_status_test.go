package mcp

// 本文件钉住两件事：
//
//  1. **状态快照里能看见每个 MCP 工具的权限键** ✓ —— 运维要登记权限时
//     照着这个键登记 ✓（模型调的是**可达名** ✓，可能是裸名 ✓，
//     与权限键**不是同一个** ⇒ 不展示就会登记错 ✗）。
//  2. **登记回调收到的是完整名** ✓（不是可达名 ✓）—— 登记用完整名 ⇒
//     MCP 工具与内置工具**分属不同名字空间** ✓。
//
// 对应 docs/hermes/registry.md §五 的调研结论 ✓。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// TestServerStatusListsToolsWithAuthzKeys 验证状态快照里带工具清单与权限键。
func TestServerStatusListsToolsWithAuthzKeys(t *testing.T) {
	manager := NewManager(BuildClientRuntimeConfig(config.MCPConfig{}), nil, true)
	conn := newFakeConnection(t, "server-a",
		[]Tool{
			{Name: "search", Description: "搜索", InputSchema: map[string]any{"type": "object"}},
			{Name: "reply", Description: "与内置重名"},
		},
		nil, nil,
	)
	manager.mu.Lock()
	manager.connections["server-a"] = conn
	manager.registerToolsLocked("server-a", conn)
	manager.mu.Unlock()

	status := manager.GetStatusSnapshot()
	require.Len(t, status.Servers, 1)
	server := status.Servers[0]
	require.Len(t, server.Tools, 2, "状态快照必须列出该服务器的工具")

	byKey := map[string]ToolStatusEntry{}
	for _, entry := range server.Tools {
		byKey[entry.AuthzKey] = entry
	}
	search, ok := byKey["server-a__search"]
	require.True(t, ok, "权限键必须是完整名 server-a__search，实际 %v", byKey)
	assert.Equal(t, "server-a", search.Server)
	assert.Equal(t, "search", search.Name, "可达名是模型调用的那个名字")
	assert.Equal(t, "search", search.ToolName, "原始工具名是服务器侧的名字")

	reply, ok := byKey["server-a__reply"]
	require.True(t, ok, "与内置同名的工具也要按完整名登记（否则会继承内置 reply 的级别 ✗）")
	assert.Equal(t, "reply", reply.Name)
}

// TestToolAuthzRegistrarReceivesFullNames 验证登记回调收到的是**完整名**。
func TestToolAuthzRegistrarReceivesFullNames(t *testing.T) {
	var received []string
	SetToolAuthzRegistrar(func(authzKey string) {
		received = append(received, authzKey)
	})
	defer SetToolAuthzRegistrar(nil)

	manager := NewManager(BuildClientRuntimeConfig(config.MCPConfig{}), nil, true)
	conn := newFakeConnection(t, "server-a",
		[]Tool{{Name: "search", InputSchema: map[string]any{"type": "object"}}},
		nil, nil,
	)
	manager.mu.Lock()
	manager.registerToolsLocked("server-a", conn)
	manager.mu.Unlock()

	require.Len(t, received, 1, "每个注册的工具都要通知宿主登记")
	assert.Equal(t, "server-a__search", received[0], "登记用的必须是完整名（不是可达名）")
}
