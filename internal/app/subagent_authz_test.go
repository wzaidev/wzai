package app

// 本文件钉住「**子代理的工具调用也必须过 authz**」这条安全不变量。
//
// 背景（来自 Hermes 委派域的 8 条 must NOT 审计 ✓）：
// 主路径在 `internal/maisaka/tool_execution.go` 的 `runBuiltinTool` 里做权限判定 ✓，
// 而子代理的执行器（`internal/app/memory_notes_subagent.go` 的 `subagentToolExecutor` ✓）
// **只检查「工具在不在授权清单里」** ✗ ⇒ **完全没有权限判定** ✗。
//
// ⇒ 后果：普通用户的一句话 → 主代理派单 → 子代理调 **operator 级**工具
// （`skill_create` / `note_manage` …）⇒ **不被拒** ✗ ⇒ **越权** ✗✗。
//
// ⇒ 修复：子代理执行器用**同一套** `policy.Check` ✓，且用**与主循环同一个身份** ✓。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/maisaka/subagent"
)

// countingTool 是会记录「被调用了几次」的工具桩。
type countingTool struct {
	name   string
	called *int
}

func (c countingTool) Name() string               { return c.name }
func (c countingTool) Description() string        { return "测试工具" }
func (c countingTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (c countingTool) Execute(context.Context, map[string]any) (any, error) {
	*c.called++
	return "ok", nil
}

// TestSubagentToolCallIsDeniedWhenPrincipalLacksPermission 验证：
// 普通用户的主体**调不动** operator 级工具 ✓ —— 而且工具**根本没被执行** ✓。
func TestSubagentToolCallIsDeniedWhenPrincipalLacksPermission(t *testing.T) {
	policy := authz.NewPolicy()
	policy.SetToolLevel("skill_create", authz.LevelOperator)

	called := 0
	exec := subagentToolExecutor(
		[]llm.ToolOption{{Name: "skill_create"}},
		subagentEnv{
			policy:    policy,
			principal: authz.Principal{Role: authz.RoleUser},
			computerTools: map[string]contracts.Tool{
				"skill_create": countingTool{name: "skill_create", called: &called},
			},
		},
	)

	out, ok, err := exec(context.Background(), subagent.ToolCall{FuncName: "skill_create"})
	require.NoError(t, err)
	assert.False(t, ok, "未授权的工具调用应当失败")
	assert.Contains(t, out, "被拒绝", "结果里要说明是被权限判定拒绝的")
	assert.Equal(t, 0, called, "被拒绝的工具调用**绝不能**真的执行（越权就发生在这一步）")
}

// TestSubagentToolCallIsAllowedForPermittedPrincipal 验证：
// 身份够（操作员）时，operator 级工具**照常能调** ✓ —— 不能把闸门关死 ✗。
func TestSubagentToolCallIsAllowedForPermittedPrincipal(t *testing.T) {
	policy := authz.NewPolicy()
	policy.SetToolLevel("skill_create", authz.LevelOperator)
	policy.SetToolLevel("note_search", authz.LevelOpen)

	called := 0
	exec := subagentToolExecutor(
		[]llm.ToolOption{{Name: "skill_create"}, {Name: "note_search"}},
		subagentEnv{
			policy:    policy,
			principal: authz.Principal{Role: authz.RoleOperator},
			computerTools: map[string]contracts.Tool{
				"skill_create": countingTool{name: "skill_create", called: &called},
			},
		},
	)

	out, ok, err := exec(context.Background(), subagent.ToolCall{FuncName: "skill_create"})
	require.NoError(t, err)
	assert.True(t, ok, "身份够时应当放行：%s", out)
	assert.Equal(t, 1, called, "放行的调用应当真的执行")
}
