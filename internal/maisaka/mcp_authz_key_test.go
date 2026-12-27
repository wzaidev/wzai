package maisaka

// 本文件验证 **MCP 工具的 authz 判定键是完整名**（`<server>__<tool>`）✓。
//
// 为什么：MCP 工具的可达名默认是**裸名**（同名冲突时才是带前缀的兜底名），
// 而裸名与内置工具共享名字空间 —— 一个叫 `reply` 的 MCP 工具若按裸名判定，
// 就会去查内置 `reply` 的权限级别 ⇒ **继承了内置工具的权限**（越权面）✗✗。
//
// 口径：**开放/拒绝保持不变**（MCP 工具未登记仍然开放 ✓ —— 它有信任闸门兜底 ✓），
// 但登记之后**只对完整名生效** ✓（`server__tool`）✓。

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/mcp"
)

// authzKeySource 是带"可达名 → 完整名"映射的 MCP 工具来源桩。
//
// 与生产 Manager 同口径：AuthzKey 返回 `<server>__<tool>` ✓。
type authzKeySource struct {
	mu      sync.Mutex
	specs   []mcp.ToolSpec
	invoked []string
	content string
}

func (s *authzKeySource) ListTools(_ context.Context) []llm.ToolOption {
	out := make([]llm.ToolOption, 0, len(s.specs))
	for _, spec := range s.specs {
		out = append(out, spec.ToToolOption())
	}
	return out
}

func (s *authzKeySource) ListToolSpecs(_ context.Context) []mcp.ToolSpec {
	return append([]mcp.ToolSpec(nil), s.specs...)
}

func (s *authzKeySource) Invoke(_ context.Context, toolName string, _ map[string]any) (*mcp.ToolExecutionResult, error) {
	s.mu.Lock()
	s.invoked = append(s.invoked, toolName)
	s.mu.Unlock()
	return &mcp.ToolExecutionResult{ToolName: toolName, Success: true, Content: s.content}, nil
}

// AuthzKey 返回可达名对应的完整名（与生产 Manager 同口径 ✓）。
func (s *authzKeySource) AuthzKey(reachable string) string {
	for _, spec := range s.specs {
		if spec.Name == reachable {
			return spec.ServerName + "__" + spec.Name
		}
	}
	return reachable
}

func (s *authzKeySource) calledTools() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.invoked...)
}

// authzKeySpec 构造一条 MCP 工具声明（server 固定为 demo ✓）。
func authzKeySpec(name string, annotation *mcp.ToolAnnotation) mcp.ToolSpec {
	return mcp.ToolSpec{
		Name:             name,
		Description:      "MCP 工具 " + name,
		ParametersSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		ProviderName:     "mcp",
		ProviderType:     "mcp",
		Annotation:       annotation,
		ServerName:       "demo",
	}
}

// TestMCPToolAuthzUsesTheFullNameNotTheBareName 验证 MCP 工具的权限判定键是
// **完整名**（`server__tool`），不会因为与内置工具同名而继承别人的权限级别。
func TestMCPToolAuthzUsesTheFullNameNotTheBareName(t *testing.T) {
	cases := []struct {
		name         string
		registered   map[string]authz.ToolLevel
		wantRejected bool
	}{
		{
			name:         "内置同名工具是 admin 级：MCP 工具不继承，照常开放",
			registered:   map[string]authz.ToolLevel{"reply": authz.LevelAdmin},
			wantRejected: false,
		},
		{
			name:         "完整名登记为 admin 级：MCP 工具被拒",
			registered:   map[string]authz.ToolLevel{"demo__reply": authz.LevelAdmin},
			wantRejected: true,
		},
		{
			name:         "什么都不登记：MCP 工具保持开放（既有口径不变）",
			registered:   nil,
			wantRejected: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 工具名与内置 `reply` 相同 ⇒ 裸名会撞名字空间 ✓。
			source := &authzKeySource{
				specs:   []mcp.ToolSpec{authzKeySpec("reply", &mcp.ToolAnnotation{ReadOnly: boolPtr(true)})},
				content: "MCP 执行成功",
			}
			rt := NewRuntime(RuntimeOptions{SessionID: "session-mcp-authz"})
			rt.SetMCPBridge(NewMCPBridge(source, mcp.NewTrustGate(), "session-mcp-authz"))
			policy := authz.NewPolicy()
			for tool, level := range tc.registered {
				policy.SetToolLevel(tool, level)
			}
			rt.SetAuthzPolicy(policy)
			rt.UpdatePrincipal("qq", "u1", "session-mcp-authz", false)

			// 先建一次工具清单 ⇒ MCP 工具进 deferred 目录 ✓（tool_call 才认它 ✓）。
			rt.allToolOptions()

			out := rt.executeBuiltinTool(context.Background(), "tool_call", map[string]any{
				"name":      "reply",
				"arguments": map[string]any{},
			})

			if tc.wantRejected {
				assert.Contains(t, out, "被拒绝", "登记为 admin 级时普通用户必须被拒")
				assert.Empty(t, source.calledTools(), "被拒的请求不得到达 MCP 服务器")
				return
			}
			assert.Contains(t, out, "MCP 执行成功", "未按完整名登记时应当照常放行")
			assert.Equal(t, []string{"reply"}, source.calledTools(), "请求必须真的到达 MCP 服务器")
		})
	}
}

// TestMCPToolInvocationStillWorksAfterAuthzKeyChange 验证换了判定键之后，
// MCP 工具的**执行链**没坏：只读工具照常执行 ✓、信任闸门照常把关 ✓。
func TestMCPToolInvocationStillWorksAfterAuthzKeyChange(t *testing.T) {
	readOnly := &authzKeySource{
		specs:   []mcp.ToolSpec{authzKeySpec("echo", &mcp.ToolAnnotation{ReadOnly: boolPtr(true)})},
		content: "只读工具执行成功",
	}
	destructive := &authzKeySource{
		specs: []mcp.ToolSpec{authzKeySpec("wipe", &mcp.ToolAnnotation{Destructive: boolPtr(true)})},
	}

	// 只读工具：信任闸门放行 ✓，结果照常回灌 ✓。
	rt := NewRuntime(RuntimeOptions{SessionID: "session-mcp-chain"})
	rt.SetMCPBridge(NewMCPBridge(readOnly, mcp.NewTrustGate(), "session-mcp-chain"))
	rt.allToolOptions()
	out := rt.executeBuiltinTool(context.Background(), "tool_call", map[string]any{
		"name":      "echo",
		"arguments": map[string]any{},
	})
	assert.Contains(t, out, "只读工具执行成功", "只读 MCP 工具应当照常执行并回灌结果")
	assert.Equal(t, []string{"echo"}, readOnly.calledTools())

	// 破坏性工具：信任闸门 fail closed（未授权 ⇒ 拒绝）✓ —— 换判定键没有削弱它 ✓。
	rt2 := NewRuntime(RuntimeOptions{SessionID: "session-mcp-chain2"})
	rt2.SetMCPBridge(NewMCPBridge(destructive, mcp.NewTrustGate(), "session-mcp-chain2"))
	rt2.allToolOptions()
	out2 := rt2.executeBuiltinTool(context.Background(), "tool_call", map[string]any{
		"name":      "wipe",
		"arguments": map[string]any{},
	})
	assert.Contains(t, out2, "需要授权", "破坏性 MCP 工具未授权时必须被信任闸门拦下")
	assert.Empty(t, destructive.calledTools(), "未授权的请求不得到达 MCP 服务器")
}

// boolPtr 返回一个 bool 指针（构造 ToolAnnotation 用）。
func boolPtr(v bool) *bool { return &v }
