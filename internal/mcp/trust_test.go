package mcp

// 信任闸门的测试。
//
// 关注点三条：
//  1. 只读工具直通，破坏性/无注解工具必须先授权；
//  2. 授权按**会话**隔离：同会话直通，换会话要重新授权；
//  3. 会话结束（ResetSession）后授权失效。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// boolPtr 返回一个 bool 指针（构造注解用）。
func boolPtr(v bool) *bool { return &v }

// readOnlyAnnotation 构造只读注解。
func readOnlyAnnotation() *ToolAnnotation {
	return &ToolAnnotation{ReadOnly: boolPtr(true)}
}

// destructiveAnnotation 构造破坏性注解。
func destructiveAnnotation() *ToolAnnotation {
	return &ToolAnnotation{Destructive: boolPtr(true)}
}

// TestTrustGateLetsReadOnlyToolsThrough 验证只读直通、破坏性需授权。
func TestTrustGateLetsReadOnlyToolsThrough(t *testing.T) {
	gate := NewTrustGate()

	// 只读工具：不需要任何授权。
	require.NoError(t, gate.Check("session-a", "search_docs", readOnlyAnnotation()),
		"只读工具应当直通")

	// 破坏性工具：未授权时必须被拦下，错误信息要指明"需要授权"与工具名。
	err := gate.Check("session-a", "delete_file", destructiveAnnotation())
	require.Error(t, err, "破坏性工具未授权时必须被拒绝")
	assert.Contains(t, err.Error(), "需要授权", "错误信息必须指明需要授权")
	assert.Contains(t, err.Error(), "delete_file", "错误信息必须带工具名")

	// 缺注解的工具：fail closed（缺注解不等于安全）。
	err = gate.Check("session-a", "unknown_tool", nil)
	require.Error(t, err, "没有注解的工具必须 fail closed")
	assert.Contains(t, err.Error(), "需要授权")

	// readOnly 显式为 false 时也不算只读。
	err = gate.Check("session-a", "write_note", &ToolAnnotation{ReadOnly: boolPtr(false)})
	require.Error(t, err, "readOnly=false 的工具不能直通")

	// 白名单里的工具视为只读（服务器不发 annotations 时的运维出口）。
	gate.SetReadOnlyAllowlist([]string{"legacy_search"})
	require.NoError(t, gate.Check("session-a", "legacy_search", nil),
		"白名单工具应当直通")
}

// TestTrustGateAuthorizationIsSessionScoped 验证授权按会话隔离。
func TestTrustGateAuthorizationIsSessionScoped(t *testing.T) {
	gate := NewTrustGate()

	// 授权前：需要授权。
	require.Error(t, gate.Check("session-a", "write_file", destructiveAnnotation()))

	// 授权一次。
	gate.Authorize("session-a", "write_file")

	// 同一会话内直通。
	require.NoError(t, gate.Check("session-a", "write_file", destructiveAnnotation()),
		"同一会话内授权后应当直通")
	// 同一会话内，另一个工具仍然要授权（授权是按工具记的）。
	require.Error(t, gate.Check("session-a", "delete_file", destructiveAnnotation()),
		"授权只对被授权的那个工具生效")

	// 另一个会话不共享授权。
	err := gate.Check("session-b", "write_file", destructiveAnnotation())
	require.Error(t, err, "不同会话之间不得共享授权")
	assert.Contains(t, err.Error(), "需要授权")

	// 会话结束 → 授权失效。
	gate.ResetSession("session-a")
	require.Error(t, gate.Check("session-a", "write_file", destructiveAnnotation()),
		"会话结束后授权必须失效")

	// 没有会话 ID 时不能授权（fail closed）。
	gate.Authorize("", "write_file")
	require.Error(t, gate.Check("", "write_file", destructiveAnnotation()),
		"没有会话上下文时不得放行")
}
