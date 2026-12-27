package maisaka

// MCP 服务器中途断开时桥接层的回归测试。
//
// 旧行为：快照一旦非空就对所有工具长期有效 ⇒ 服务器中途断开后，
// deferred 目录里仍留着它的工具，模型调用时只会拿到底层连接错误。
// 修复后：桥接通过可选的连通性接口实时过滤陈旧工具，并在被调用时
// 明确回复「暂不可用」，绝不向已断开的服务器发请求。
//
// 两条用例：
//   1. 断开 ⇒ DeferredSpecs 过滤掉该工具；直接调用得到「暂不可用」且
//      来源的 Invoke 未被调用；下一次目录同步移除陈旧目录项；
//   2. 对照组：在线时工具照常可调用；重新上线后目录项恢复。

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/mcp"
)

// connectivityStubMCP 在 stubMCPToolSource 之上实现可选连通性接口。
type connectivityStubMCP struct {
	*stubMCPToolSource
	mu     sync.Mutex
	online map[string]bool
}

func (s *connectivityStubMCP) ToolConnected(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.online[name]
	if !ok {
		return true
	}
	return v
}

func (s *connectivityStubMCP) setOnline(name string, online bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.online == nil {
		s.online = map[string]bool{}
	}
	s.online[name] = online
}

var _ MCPToolSource = (*connectivityStubMCP)(nil)
var _ MCPToolConnectivity = (*connectivityStubMCP)(nil)

// TestMCPDisconnectedToolsExcludedAndExplainedUnavailable 验证断开后的完整语义。
func TestMCPDisconnectedToolsExcludedAndExplainedUnavailable(t *testing.T) {
	source := &connectivityStubMCP{
		stubMCPToolSource: &stubMCPToolSource{
			specs: []mcp.ToolSpec{
				stubMCPToolSpec("mcp_search_docs", &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)}),
				stubMCPToolSpec("mcp_other", &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)}),
			},
			content: "不应被返回",
		},
		online: map[string]bool{"mcp_search_docs": true, "mcp_other": true},
	}
	const sessionID = "session-mcp-disconnect"
	bridge := NewMCPBridge(source, mcp.NewTrustGate(), sessionID)
	rt := NewRuntime(RuntimeOptions{SessionID: sessionID})
	rt.SetMCPBridge(bridge)

	// 初始同步：两个工具都在目录里。
	_ = rt.allToolOptions()
	rt.mu.RLock()
	reg := rt.toolRegistry
	rt.mu.RUnlock()
	require.NotNil(t, reg)
	_, ok := reg.Get("mcp_search_docs")
	require.True(t, ok, "在线时工具应在 deferred 目录里")

	// 服务器中途断开。
	source.setOnline("mcp_search_docs", false)

	assert.Len(t, bridge.DeferredSpecs(context.Background()), 1,
		"断开服务器的工具应从 deferred 目录实时过滤掉")
	assert.Len(t, bridge.ToolOptions(context.Background()), 1)

	out := rt.executeBuiltinTool(context.Background(), "mcp_search_docs", map[string]any{})
	assert.Contains(t, out, "暂不可用", "断开后调用应明确回复暂不可用：%s", out)
	assert.Contains(t, out, "未连接", "应说明服务器未连接：%s", out)
	assert.Equal(t, 0, source.callCount(), "服务器断开后绝不能继续向它发请求")

	// 下一次构建工具面时目录同步会移除陈旧条目。
	_ = rt.allToolOptions()
	_, ok = reg.Get("mcp_search_docs")
	assert.False(t, ok, "陈旧的断开工具应从 deferred 目录中移除")
	_, ok = reg.Get("mcp_other")
	assert.True(t, ok, "仍在线服务器的工具不受影响")
}

// TestMCPConnectedToolStillCallableAndRecoversAfterReconnect 是对照组：
// 在线时可正常调用；重新上线后目录项恢复（桥接快照本身不丢工具定义）。
func TestMCPConnectedToolStillCallableAndRecoversAfterReconnect(t *testing.T) {
	source := &connectivityStubMCP{
		stubMCPToolSource: &stubMCPToolSource{
			specs: []mcp.ToolSpec{
				stubMCPToolSpec("mcp_search_docs", &mcp.ToolAnnotation{ReadOnly: mcpBoolPtr(true)}),
			},
			content: "搜索结果",
		},
		online: map[string]bool{"mcp_search_docs": true},
	}
	bridge := NewMCPBridge(source, mcp.NewTrustGate(), "session-mcp-reconnect")

	// 先抓一次快照（真实会话由 allToolOptions 触发），信任闸门才知道该工具是只读的。
	require.Len(t, bridge.DeferredSpecs(context.Background()), 1)

	out := bridge.Execute(context.Background(), "mcp_search_docs", nil)
	assert.Equal(t, "搜索结果", out, "在线时照常返回工具结果")
	assert.Equal(t, 1, source.callCount())

	source.setOnline("mcp_search_docs", false)
	assert.Empty(t, bridge.DeferredSpecs(context.Background()), "断开后目录应为空")

	source.setOnline("mcp_search_docs", true)
	assert.Len(t, bridge.DeferredSpecs(context.Background()), 1, "重新上线后工具应恢复可见")
	assert.Len(t, bridge.ToolOptions(context.Background()), 1)
}
