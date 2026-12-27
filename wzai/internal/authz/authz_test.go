package authz

// 权限判定与内部签名的单元测试（authz.go）。
//
// 这些是安全边界：角色解析、角色降权、工具分级、审计留痕、内部消息防伪。
// 此前 authz.go 本身**没有任何测试**（只有 approval_test.go 覆盖审批门）。

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseRoleRoundTrip 验证角色名解析与输出。
func TestParseRoleRoundTrip(t *testing.T) {
	cases := map[string]Role{
		"admin": RoleAdmin, "ADMIN": RoleAdmin, " administrator ": RoleAdmin,
		"operator": RoleOperator, "op": RoleOperator,
		"system": RoleSystem, "trigger": RoleSystem, "internal": RoleSystem,
		"": RoleUser, "unknown": RoleUser, "user": RoleUser,
	}
	for in, want := range cases {
		assert.Equal(t, want, ParseRole(in), "ParseRole(%q)", in)
	}
	for _, r := range []Role{RoleUser, RoleOperator, RoleAdmin, RoleSystem} {
		assert.Equal(t, r, ParseRole(r.String()), "String() 与 ParseRole 应可往返")
	}
}

// TestParseToolLevel 验证工具级别解析。
func TestParseToolLevel(t *testing.T) {
	assert.Equal(t, LevelAdmin, ParseToolLevel("admin"))
	assert.Equal(t, LevelAdmin, ParseToolLevel("system"))
	assert.Equal(t, LevelOperator, ParseToolLevel("operator"))
	assert.Equal(t, LevelOperator, ParseToolLevel("write"))
	assert.Equal(t, LevelOpen, ParseToolLevel("whatever"))
	assert.Equal(t, "admin", LevelAdmin.String())
	assert.Equal(t, "operator", LevelOperator.String())
	assert.Equal(t, "open", LevelOpen.String())
}

// TestResolveRole 验证角色解析规则。
func TestResolveRole(t *testing.T) {
	p := NewPolicy()

	// 本机来源一律 admin。
	assert.Equal(t, RoleAdmin, p.ResolveRole(Principal{IsLocal: true, Role: RoleUser}))

	// 操作员名单。
	p.AddOperator("qq", "u-admin")
	assert.Equal(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "u-admin"}))
	// 大小写/空白不敏感。
	p.AddOperator("QQ", " u-space ")
	assert.Equal(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "u-space"}))

	// 插件转发一律降为普通用户（防冒充）。
	assert.Equal(t, RoleUser, p.ResolveRole(Principal{
		Platform: "qq", UserID: "x", Role: RoleAdmin, RelayedByPlugin: true,
	}))
	assert.Equal(t, RoleUser, p.ResolveRole(Principal{
		Platform: "qq", UserID: "x", Role: RoleOperator, RelayedByPlugin: true,
	}))

	// 其余按声明角色。
	assert.Equal(t, RoleAdmin, p.ResolveRole(Principal{Platform: "webui", UserID: "y", Role: RoleAdmin}))

	// 移除操作员后不再享受操作员权限。
	p.RemoveOperator("qq", "u-admin")
	assert.NotEqual(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "u-admin"}))
}

// TestCheckByToolLevel 验证不同工具级别的准入。
func TestCheckByToolLevel(t *testing.T) {
	p := NewPolicy()

	// 开放工具：任何角色都行。
	require.NoError(t, p.Check(Principal{Platform: "qq", UserID: "u", Role: RoleUser}, "query_memory"))

	// 操作员工具：普通用户被拒，操作员放行。
	err := p.Check(Principal{Platform: "qq", UserID: "u", Role: RoleUser}, "note_add")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "权限不足")
	require.NoError(t, p.Check(Principal{Platform: "qq", UserID: "u", Role: RoleOperator}, "note_add"))

	// 管理员工具：操作员被拒，管理员放行。
	err = p.Check(Principal{Platform: "qq", UserID: "u", Role: RoleOperator}, "run_command")
	require.Error(t, err)
	require.NoError(t, p.Check(Principal{Platform: "qq", UserID: "u", Role: RoleAdmin}, "run_command"))
}

// TestCheckSandboxToolsAreAdmin 验证电脑沙盒工具不会漏成开放级别。
//
// 沙盒提供 run_command / write_file / read_file / list_dir，
// 其中前两个等于系统级权限，绝不能因为漏配而默认开放。
func TestCheckSandboxToolsAreAdmin(t *testing.T) {
	p := NewPolicy()
	user := Principal{Platform: "qq", UserID: "u", Role: RoleUser}
	for _, tool := range []string{"run_command", "write_file"} {
		assert.Equal(t, LevelAdmin, p.ToolLevelOf(tool), "%s 必须是 admin 级别", tool)
		assert.Error(t, p.Check(user, tool), "%s 不应放行普通用户", tool)
	}
	assert.Equal(t, LevelOperator, p.ToolLevelOf("read_file"))
	assert.Equal(t, LevelOpen, p.ToolLevelOf("list_dir"))
}

// TestSetToolLevelOverride 验证工具级别可被覆盖。
func TestSetToolLevelOverride(t *testing.T) {
	p := NewPolicy()
	p.SetToolLevel("query_memory", LevelAdmin)
	assert.Equal(t, LevelAdmin, p.ToolLevelOf("query_memory"))
	assert.Error(t, p.Check(Principal{Platform: "qq", UserID: "u", Role: RoleUser}, "query_memory"))
}

// TestAuditRecordsResolvedRole 验证审计记录的是**实际判定用的角色**。
//
// 插件转发的 admin 请求会被降权成 user 并被拒；审计里必须显示 user，
// 否则排障时会被「明明是 admin 为什么被拒」带偏。
func TestAuditRecordsResolvedRole(t *testing.T) {
	p := NewPolicy()
	p.SetAuditEnabled(true)

	require.Error(t, p.Check(Principal{
		Platform: "qq", UserID: "u", Role: RoleAdmin, RelayedByPlugin: true,
	}, "run_command"))

	entries := p.AuditSnapshot()
	require.Len(t, entries, 1)
	assert.Equal(t, "user", entries[0].Role, "审计应记录降权后的实际角色")
	assert.False(t, entries[0].Allowed)
	assert.Equal(t, "run_command", entries[0].Action)
}

// TestAuditDisabled 验证关闭审计后不留记录。
func TestAuditDisabled(t *testing.T) {
	p := NewPolicy()
	p.SetAuditEnabled(false)
	require.NoError(t, p.Check(Principal{Platform: "qq", UserID: "u", Role: RoleUser}, "query_memory"))
	assert.Empty(t, p.AuditSnapshot())
}

// TestAuditBounded 验证审计日志有界（不会无限增长）。
func TestAuditBounded(t *testing.T) {
	p := NewPolicy()
	p.SetAuditEnabled(true)
	for i := 0; i < 600; i++ {
		require.NoError(t, p.Check(Principal{Platform: "qq", UserID: "u", Role: RoleUser}, "query_memory"))
	}
	assert.Len(t, p.AuditSnapshot(), 500)
}

// TestSignInternalVerify 验证内部消息签名的校验。
func TestSignInternalVerify(t *testing.T) {
	now := time.Now()
	sig := SignInternal("qq", "u1", now)

	assert.True(t, VerifyInternal("qq", "u1", sig, now), "正确签名应通过")
	assert.False(t, VerifyInternal("qq", "u2", sig, now), "用户不同应失败")
	assert.False(t, VerifyInternal("webui", "u1", sig, now), "平台不同应失败")
	assert.False(t, VerifyInternal("qq", "u1", "", now), "空签名应失败")
	assert.False(t, VerifyInternal("qq", "u1", strings.ToUpper(sig), now), "被篡改的签名应失败")
	assert.False(t, VerifyInternal("qq", "u1", sig[:len(sig)-2]+"00", now), "被改写的签名应失败")
}

// TestVerifyInternalReplayWindow 验证防重放窗口。
//
// 签名按 5 分钟窗口计算。校验时接受「签名所在窗口」与「下一个窗口」，
// 所以一个签名从窗口开始起最长可用约 10 分钟；更早或更晚都必须失效。
func TestVerifyInternalReplayWindow(t *testing.T) {
	now := time.Now()
	sig := SignInternal("qq", "u1", now)

	// 同一窗口内有效。
	assert.True(t, VerifyInternal("qq", "u1", sig, now))
	// 下一个窗口仍然有效（窗口切换时不会把还在用的签名判死）。
	assert.True(t, VerifyInternal("qq", "u1", sig, now.Add(5*time.Minute)))
	// 再下一个窗口失效。
	assert.False(t, VerifyInternal("qq", "u1", sig, now.Add(10*time.Minute)))
	// 上一个窗口就失效（签名不会「提前」生效）。
	assert.False(t, VerifyInternal("qq", "u1", sig, now.Add(-5*time.Minute)))
	// 很久之后失效。
	assert.False(t, VerifyInternal("qq", "u1", sig, now.Add(2*time.Hour)))
}

// TestInternalSignatureStable 验证签名密钥在进程内稳定。
func TestInternalSignatureStable(t *testing.T) {
	a := InternalSignature()
	b := InternalSignature()
	assert.Equal(t, a, b, "签名密钥必须稳定")
	assert.Len(t, a, 32, "签名密钥应为 32 字节")
}
