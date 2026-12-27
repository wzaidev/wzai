package mcp

// MCP 服务器中途断开的回归测试。
//
// 旧行为：stdio 读循环退出（子进程死亡）后 Connection.connected 永远保持 true，
// Manager.ToolSpecs / ToolOptions / ToolCount 仍把死服务器的工具当在线工具暴露，
// 状态快照也显示在线 —— 模型会一直调用一个不可能成功的工具。
//
// 两条用例：
//   1. 底层 *Conn 关闭（管道断开）⇒ Connection 自动标记为断开；
//   2. 连接标记断开后 ⇒ Manager 的工具清单/计数/连通性探测全部实时排除它，
//      且调用返回明确失败（未连接）。

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// TestConnectionMarksDisconnectedWhenTransportCloses 验证：
// stdio 管道断开（读循环 EOF）后，Connection 必须自动变为未连接。
func TestConnectionMarksDisconnectedWhenTransportCloses(t *testing.T) {
	pr, pw := io.Pipe()
	conn := NewConn(pr, pw)
	t.Cleanup(func() { _ = conn.Close() })

	c := NewConnection(
		ServerRuntimeConfig{Name: "dies", Transport: TransportStdio},
		BuildClientRuntimeConfig(config.MCPConfig{}), nil, false,
	)
	c.mu.Lock()
	c.caller = conn
	c.connected = true
	c.mu.Unlock()
	c.watchConn(conn)

	require.True(t, c.IsConnected(), "刚建立的连接应为已连接")

	// 模拟子进程退出 / 管道断开：读循环读到 EOF 后 finish() 关闭 Done()。
	require.NoError(t, pw.Close())

	require.Eventually(t, func() bool { return !c.IsConnected() }, 2*time.Second, 5*time.Millisecond,
		"底层传输关闭后连接必须标记为断开（否则工具清单永远显示在线）")
	assert.Equal(t, "MCP 连接已断开", c.LastError())
}

// TestManagerExcludesDisconnectedServerTools 验证：
// 服务器断开后，ToolSpecs/ToolOptions/计数/连通性探测全部实时排除它，
// 且调用返回明确失败而不是继续打到死连接。
func TestManagerExcludesDisconnectedServerTools(t *testing.T) {
	manager := NewManager(BuildClientRuntimeConfig(config.MCPConfig{}), nil, true)
	conn := newFakeConnection(t, "server-a",
		[]Tool{{Name: "search", InputSchema: map[string]any{"type": "object"}}},
		nil, nil,
	)
	manager.mu.Lock()
	manager.connections["server-a"] = conn
	manager.registerToolsLocked("server-a", conn)
	manager.mu.Unlock()

	require.Len(t, manager.ToolSpecs(), 1, "在线时应暴露工具")
	require.Len(t, manager.ToolOptions(), 1)
	require.Equal(t, 1, manager.ToolCount())
	require.True(t, manager.ToolConnected("search"))

	// 服务器中途断开。
	conn.markDisconnected()

	assert.False(t, conn.IsConnected())
	assert.Empty(t, manager.ToolSpecs(), "断开后不得再暴露该服务器的工具")
	assert.Empty(t, manager.ToolOptions(), "断开后不得再返回该服务器的工具定义")
	assert.Equal(t, 0, manager.ToolCount(), "断开后工具计数必须归零")
	assert.False(t, manager.ToolConnected("search"), "断开后连通性探测应返回 false")

	res := manager.CallToolRequest(context.Background(), ToolCallRequest{ToolName: "search"})
	require.NotNil(t, res)
	assert.False(t, res.Success, "断开后的调用必须失败")
	assert.Contains(t, res.ErrorMessage, "未连接")
}
