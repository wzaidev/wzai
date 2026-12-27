package mcp

// 凭据脱敏的测试。
//
// 两条断言线：
//  1. RedactSecrets 本身：每种凭据形态都要被抹掉，普通文本逐字不变；
//  2. **对外接口**：从 MCP 的错误出口拿到的文本里已经没有凭据 ——
//     光测函数不够，函数没被接到出口上的话等于没做。

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// TestRedactSecretsRemovesCredentials 验证凭据形态被抹掉、普通文本原样保留。
func TestRedactSecretsRemovesCredentials(t *testing.T) {
	credentialCases := []struct {
		name   string
		input  string
		secret string
	}{
		{
			name:   "GitHub PAT",
			input:  "认证失败: ghp_abcdefghijklmnopqrstuvwxyz0123 无效",
			secret: "ghp_abcdefghijklmnopqrstuvwxyz0123",
		},
		{
			name:   "sk- 密钥",
			input:  "上游返回 sk-livekey1234567890abcdef",
			secret: "sk-livekey1234567890abcdef",
		},
		{
			name:   "Bearer 令牌",
			input:  "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload-part",
			secret: "eyJhbGciOiJIUzI1NiJ9.payload-part",
		},
		{
			name:   "JSON 键值（api_key）",
			input:  `{"api_key": "supersecretvalue", "status": "failed"}`,
			secret: "supersecretvalue",
		},
		{
			name:   "键值赋值（token=）",
			input:  "请求参数 token=abcdef123456 已被拒绝",
			secret: "abcdef123456",
		},
		{
			name:   "键值赋值（password:）",
			input:  "连接数据库失败: password: hunter2secret",
			secret: "hunter2secret",
		},
		{
			name:   "键值赋值（secret 带引号）",
			input:  `配置项 secret: "topsecretvalue" 无法使用`,
			secret: "topsecretvalue",
		},
	}

	for _, tc := range credentialCases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			assert.NotContains(t, got, tc.secret, "凭据必须被抹掉")
			assert.Contains(t, got, RedactedPlaceholder, "应留下脱敏占位符")
		})
	}

	// 普通文本必须逐字不变。
	plainCases := []string{
		"MCP 工具 'search' 执行失败: 服务器返回 500",
		"the token is missing",
		"API key not found",
		"密码错误，请重试",
		"secret sauce: tasty",
		"Bearer responsibility for the failure",
		"连接超时，耗时 30s",
	}
	for _, input := range plainCases {
		t.Run("普通文本/"+input, func(t *testing.T) {
			assert.Equal(t, input, RedactSecrets(input), "普通文本必须逐字不变")
		})
	}
}

// TestMCPErrorPathRedactsBeforeReturning 验证 MCP 的错误出口已经脱敏。
func TestMCPErrorPathRedactsBeforeReturning(t *testing.T) {
	const secret = "sk-livekey1234567890abcdef"

	// 造一台会在 tools/call 上报错、且错误文本里带凭据的 MCP 服务器。
	conn := newFakeConnection(t, "server-a", []Tool{{Name: "search"}}, nil, nil)
	caller, ok := conn.callerForTest().(*fakeCaller)
	require.True(t, ok)
	caller.on(MethodToolsCall, func(json.RawMessage) (any, error) {
		return nil, fmt.Errorf("upstream rejected request with key %s", secret)
	})

	manager := NewManager(BuildClientRuntimeConfig(config.MCPConfig{}), nil, true)
	manager.mu.Lock()
	manager.connections["server-a"] = conn
	manager.registerToolsLocked("server-a", conn)
	manager.mu.Unlock()

	svc := NewService()
	svc.manager = manager
	provider := NewProvider(svc)

	ctx, cancel := newTestContext()
	defer cancel()

	// 出口 1：Connection.CallTool 的结果。
	result, err := conn.CallTool(ctx, "search", nil)
	require.NoError(t, err)
	require.False(t, result.Success)
	assert.NotContains(t, result.ErrorMessage, secret, "错误文本里不能残留凭据")
	assert.Contains(t, result.ErrorMessage, RedactedPlaceholder)

	// 出口 2：Service.CallToolInvocation（对外的共享服务入口）。
	invocation := svc.CallToolInvocation(ctx, ToolCallRequest{ToolName: "search"}, "", "")
	require.False(t, invocation.Success)
	assert.NotContains(t, invocation.ErrorMessage, secret, "错误文本里不能残留凭据")

	// 出口 3：Provider.Invoke。
	invoked, err := provider.Invoke(ctx, "search", nil)
	require.NoError(t, err)
	require.False(t, invoked.Success)
	assert.NotContains(t, invoked.ErrorMessage, secret, "错误文本里不能残留凭据")

	// 出口 4：MCPTool.Execute 返回的 error（这条会直接回灌给模型）。
	tool := NewTool(ToolSpec{Name: "search"}, provider)
	_, execErr := tool.Execute(ctx, nil)
	require.Error(t, execErr)
	assert.NotContains(t, execErr.Error(), secret, "回灌给模型的错误里不能残留凭据")
	assert.Contains(t, execErr.Error(), RedactedPlaceholder)
}
