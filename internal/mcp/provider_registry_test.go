package mcp

// provider.go 的工具注册语义测试。
//
// 关键不变式：**同名工具不覆盖**。
// contracts.ToolRegistry 的实现允许静默覆盖（应用层的 simpleToolRegistry
// 就是直接 `r.tools[tool.Name()] = tool`），所以 MCP 侧必须自己保证
// 「同名跳过」——否则一个 MCP 服务器就能顶掉同名的内置工具，模型调到的
// 就不再是宿主以为的那个实现。

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
)

// overwriteToolSink 是 contracts.ToolRegistry 的最小实现：**同名时静默覆盖**
// （与 internal/app 的 simpleToolRegistry 行为一致）。
type overwriteToolSink struct {
	mu    sync.Mutex
	tools map[string]contracts.Tool
}

func (s *overwriteToolSink) Register(tool contracts.Tool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tools == nil {
		s.tools = map[string]contracts.Tool{}
	}
	s.tools[tool.Name()] = tool
	return nil
}

func (s *overwriteToolSink) Unregister(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tools, name)
}

func (s *overwriteToolSink) Get(name string) (contracts.Tool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tool, ok := s.tools[name]
	return tool, ok
}

func (s *overwriteToolSink) List() []contracts.Tool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]contracts.Tool, 0, len(s.tools))
	for _, tool := range s.tools {
		out = append(out, tool)
	}
	return out
}

// stubTool 是最小的 contracts.Tool 实现。
type stubTool struct {
	name string
}

func (t stubTool) Name() string        { return t.name }
func (t stubTool) Description() string { return "宿主原有实现" }
func (t stubTool) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}

func (t stubTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	return "原有实现", nil
}

// newSpecService 造一个带一台假 MCP 服务器的服务。
func newSpecService(t *testing.T, toolNames ...string) *Service {
	t.Helper()
	manager := NewManager(BuildClientRuntimeConfig(config.MCPConfig{}), nil, true)
	tools := make([]Tool, 0, len(toolNames))
	for _, name := range toolNames {
		tools = append(tools, Tool{Name: name, Description: "MCP 版 " + name})
	}
	conn := newFakeConnection(t, "server-a", tools, nil, nil)

	manager.mu.Lock()
	manager.connections["server-a"] = conn
	manager.registerToolsLocked("server-a", conn)
	manager.mu.Unlock()

	svc := NewService()
	svc.manager = manager
	return svc
}

// TestRegistrySkipsDuplicateToolNames 验证同名工具不会被 MCP 覆盖。
func TestRegistrySkipsDuplicateToolNames(t *testing.T) {
	svc := newSpecService(t, "read_file", "mcp_only_tool")
	sink := &overwriteToolSink{}

	// 宿主先有一个同名工具。
	require.NoError(t, sink.Register(stubTool{name: "read_file"}))

	count, err := Registry(sink, NewProvider(svc))
	require.NoError(t, err)
	assert.Equal(t, 1, count, "只有不冲突的那个工具应当被注册")

	// 同名工具必须保留宿主原有实现，不能被 MCP 版顶掉。
	got, ok := sink.Get("read_file")
	require.True(t, ok)
	assert.Equal(t, "宿主原有实现", got.Description(), "同名工具必须保留原有实现")

	// 不冲突的工具正常注册。
	got, ok = sink.Get("mcp_only_tool")
	require.True(t, ok)
	assert.Contains(t, got.Description(), "MCP 版")
}
