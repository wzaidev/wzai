package agent

// 本文件对应 Python 版 src/agent/policy.py 的移植回归测试：
//   1. 三档权限策略归一化（旧别名不静默升级到 full_access）与 ACP option 选择
//      （单次决策严格不提权为持久授权）；
//   2. 路径提取 / 工作区 containment 与三档策略判定的边界（含 fail closed）。

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func outcomeOf(t *testing.T, response map[string]any) (string, string) {
	t.Helper()
	outcome, ok := response["outcome"].(map[string]any)
	require.True(t, ok, "响应必须包含 outcome 对象: %#v", response)
	kind, _ := outcome["outcome"].(string)
	optionID, _ := outcome["optionId"].(string)
	return kind, optionID
}

// TestPermissionPolicyNormalizationAndOptionSelection 验证别名归一化与 option 选择。
func TestPermissionPolicyNormalizationAndOptionSelection(t *testing.T) {
	// ① 归一化：兼容旧别名与连字符写法；非法值原样返回。
	cases := map[string]string{
		"approval_required": "approval_required",
		"approval-required": "approval_required",
		"ask":               "approval_required",
		"auto_accept_edits": "auto_accept_edits",
		"auto-accept-edits": "auto_accept_edits",
		"auto":              "auto_accept_edits",
		"full_access":       "full_access",
		"full-access":       "full_access",
		"always_allow":      "full_access",
		"allow":             "full_access",
		"  AUTO  ":          "auto_accept_edits",
	}
	for input, want := range cases {
		got, ok := NormalizePermissionPolicy(input).(PermissionPolicyMode)
		require.True(t, ok, "输入 %q 应归一化为合法模式，实际 %T", input, NormalizePermissionPolicy(input))
		assert.Equal(t, want, string(got), "输入 %q 应归一化为 %q", input, want)
	}
	assert.Equal(t, "superuser", NormalizePermissionPolicy("superuser"), "非法值原样返回交由校验报错")
	assert.Equal(t, 123, NormalizePermissionPolicy(123), "非字符串原样返回")
	assert.True(t, IsValidPermissionPolicy("ask"))
	assert.False(t, IsValidPermissionPolicy("superuser"))

	// ② option 选择：allow_once 只能选 allow_once，绝不被替换成 allow_always。
	options := []map[string]any{
		{"kind": "allow_always", "optionId": "opt-always"},
		{"kind": "allow_once", "optionId": "opt-once"},
		{"kind": "reject_once", "optionId": "opt-reject"},
		{"kind": "reject_always", "optionId": "opt-reject-always"},
	}
	response, matched := SelectPermissionOption(options, PermissionAllowOnce)
	kind, optionID := outcomeOf(t, response)
	assert.Equal(t, "selected", kind)
	assert.Equal(t, "opt-once", optionID, "allow_once 决策必须选单次选项，不能提权成持久授权")
	require.NotNil(t, matched)
	assert.Equal(t, "allow_once", *matched)

	response, matched = SelectPermissionOption(options, PermissionAllowAlways)
	kind, optionID = outcomeOf(t, response)
	assert.Equal(t, "selected", kind)
	assert.Equal(t, "opt-always", optionID)
	require.NotNil(t, matched)
	assert.Equal(t, "allow_always", *matched)

	// 只有 allow_once 时 allow_always 退化选 allow_once（安全方向）。
	onlyOnce := []map[string]any{{"kind": "allow_once", "optionId": "opt-once"}}
	response, matched = SelectPermissionOption(onlyOnce, PermissionAllowAlways)
	_, optionID = outcomeOf(t, response)
	assert.Equal(t, "opt-once", optionID)
	require.NotNil(t, matched)
	assert.Equal(t, "allow_once", *matched)

	// reject_always 无 reject_always 时退到 reject_once。
	onlyRejectOnce := []map[string]any{{"kind": "reject_once", "optionId": "opt-reject"}}
	response, matched = SelectPermissionOption(onlyRejectOnce, PermissionRejectAlways)
	_, optionID = outcomeOf(t, response)
	assert.Equal(t, "opt-reject", optionID)
	require.NotNil(t, matched)
	assert.Equal(t, "reject_once", *matched)

	// 无匹配 ⇒ cancelled。
	response, matched = SelectPermissionOption([]map[string]any{{"kind": "allow_once", "optionId": "opt-once"}}, PermissionRejectOnce)
	kind, _ = outcomeOf(t, response)
	assert.Equal(t, "cancelled", kind)
	assert.Nil(t, matched)
	assert.Equal(t, "cancelled", func() string {
		r := PickPermissionOption(nil, PermissionAllowOnce)
		k, _ := outcomeOf(t, r)
		return k
	}())
}

// TestPermissionPolicyEvaluationAndChangedPaths 验证路径提取、工作区 containment 与三档策略判定。
func TestPermissionPolicyEvaluationAndChangedPaths(t *testing.T) {
	// ---- ① 路径提取 ----
	t.Run("路径提取", func(t *testing.T) {
		got := ExtractChangedPaths(map[string]any{
			"kind":     "edit",
			"rawInput": map[string]any{"path": "a.txt"},
		})
		require.False(t, got.Unknown)
		assert.Equal(t, []string{"a.txt"}, got.Paths)

		got = ExtractChangedPaths(map[string]any{
			"kind": "edit",
			"rawInput": map[string]any{
				"oldPath": "old.txt", "newPath": "new.txt",
			},
		})
		require.False(t, got.Unknown)
		assert.Equal(t, []string{"old.txt", "new.txt"}, got.Paths)

		// 未解析 patch/diff ⇒ 不能确认路径完整 ⇒ unknown（fail closed）。
		got = ExtractChangedPaths(map[string]any{
			"kind":     "edit",
			"rawInput": map[string]any{"path": "a.txt", "patch": "diff --git ..."},
		})
		assert.True(t, got.Unknown, "含 patch/diff 时必须按 unknown 处理")
		got = ExtractChangedPaths(map[string]any{
			"kind":     "edit",
			"rawInput": map[string]any{"path": "a.txt", "diff": "..."},
		})
		assert.True(t, got.Unknown)

		// 嵌套 edits 列表（带 path 时允许只写正文的项）。
		got = ExtractChangedPaths(map[string]any{
			"kind": "edit",
			"rawInput": map[string]any{
				"path": "main.go",
				"edits": []any{
					map[string]any{"oldText": "a", "newText": "b"},
					map[string]any{"path": "sub/x.go"},
				},
			},
		})
		require.False(t, got.Unknown)
		assert.Equal(t, []string{"main.go", "sub/x.go"}, got.Paths)

		// 嵌套 edits 项没有任何主路径（且没有外层主路径）⇒ unknown。
		got = ExtractChangedPaths(map[string]any{
			"kind":     "edit",
			"rawInput": map[string]any{"edits": []any{map[string]any{"oldText": "a", "newText": "b"}}},
		})
		assert.True(t, got.Unknown)

		// 不可校验路径（波浪号 / URL scheme）⇒ unknown。
		got = ExtractChangedPaths(map[string]any{
			"kind": "edit", "rawInput": map[string]any{"path": "~/secret"},
		})
		assert.True(t, got.Unknown)
		got = ExtractChangedPaths(map[string]any{
			"kind": "edit", "rawInput": map[string]any{"path": "file:///tmp/x"},
		})
		assert.True(t, got.Unknown)

		// content diff 的 changes：move 取 oldPath+path；未知 operation ⇒ unknown。
		got = ExtractChangedPaths(map[string]any{
			"kind": "edit",
			"content": []any{
				map[string]any{"type": "content", "text": "说明"},
				map[string]any{
					"type": "diff",
					"changes": []any{
						map[string]any{"operation": "modify", "path": "a.txt"},
						map[string]any{"operation": "move", "oldPath": "b.txt", "path": "c.txt"},
					},
				},
			},
		})
		require.False(t, got.Unknown)
		assert.Equal(t, []string{"a.txt", "b.txt", "c.txt"}, got.Paths)
		got = ExtractChangedPaths(map[string]any{
			"kind": "edit",
			"content": []any{
				map[string]any{"type": "diff", "changes": []any{
					map[string]any{"operation": "weird", "path": "a.txt"},
				}},
			},
		})
		assert.True(t, got.Unknown)

		// locations 列表取 path。
		got = ExtractChangedPaths(map[string]any{
			"kind":      "edit",
			"locations": []any{map[string]any{"path": "loc.txt"}},
		})
		require.False(t, got.Unknown)
		assert.Equal(t, []string{"loc.txt"}, got.Paths)

		// 非读操作 rawInput 不是对象 ⇒ unknown；读操作忽略字符串 rawInput。
		got = ExtractChangedPaths(map[string]any{"kind": "edit", "rawInput": "rm -rf /"})
		assert.True(t, got.Unknown)
		got = ExtractChangedPaths(map[string]any{"kind": "read", "rawInput": "just text"})
		assert.False(t, got.Unknown)
		assert.Empty(t, got.Paths)

		// 合并：任一 unknown ⇒ unknown；已知去重；超过上限 ⇒ unknown。
		assert.True(t, MergeChangedPaths(UnknownChangedPaths(), KnownChangedPaths("a")).Unknown)
		assert.True(t, MergeChangedPaths(KnownChangedPaths("a"), UnknownChangedPaths()).Unknown)
		merged := MergeChangedPaths(KnownChangedPaths("a", "b"), KnownChangedPaths("b", "c"))
		assert.Equal(t, []string{"a", "b", "c"}, merged.Paths)
		// 生成唯一的路径名（避免重复导致数量不足）。
		many := make([]string, maxChangedPaths+1)
		for i := range many {
			many[i] = filepath.Join("dir", "p"+itoa(i))
		}
		assert.True(t, MergeChangedPaths(KnownChangedPaths(many...), KnownChangedPaths()).Unknown,
			"超过 MAX_CHANGED_PATHS 必须按 unknown 处理")
	})

	// ---- ② 工作区 containment ----
	root := t.TempDir()
	outside := t.TempDir()
	absRoot, err := filepath.Abs(root)
	require.NoError(t, err)
	absOutside, err := filepath.Abs(outside)
	require.NoError(t, err)

	t.Run("工作区containment", func(t *testing.T) {
		assert.True(t, IsWithinWorkspace(KnownChangedPaths("a.txt", filepath.Join(root, "sub", "b.txt")), &absRoot, nil))
		assert.False(t, IsWithinWorkspace(KnownChangedPaths("../escape.txt"), &absRoot, nil))
		assert.False(t, IsWithinWorkspace(KnownChangedPaths(filepath.Join(absOutside, "x.txt")), &absRoot, nil))
		assert.False(t, IsWithinWorkspace(UnknownChangedPaths(), &absRoot, nil), "unknown 必须 fail closed")
		assert.False(t, IsWithinWorkspace(KnownChangedPaths(), &absRoot, nil), "空路径集合必须 fail closed")
		assert.False(t, IsWithinWorkspace(KnownChangedPaths("a.txt"), nil, nil), "没有工作目录根时 fail closed")
		// extraRoots 允许显式额外根目录。
		assert.True(t, IsWithinWorkspace(
			KnownChangedPaths(filepath.Join(absOutside, "x.txt")),
			&absRoot, []string{absOutside},
		))
		// 前缀相似但不在根内（/root-evil 不是 /root 的子路径）。
		sibling := absRoot + "-evil"
		assert.False(t, IsWithinWorkspace(KnownChangedPaths(filepath.Join(sibling, "x")), &absRoot, nil))

		// 符号链接逃逸（无权限创建链接的平台跳过，只测 .. 已由上覆盖）。
		if err := os.Symlink(absOutside, filepath.Join(root, "link")); err == nil {
			assert.False(t, IsWithinWorkspace(KnownChangedPaths("link/escape.txt"), &absRoot, nil),
				"经符号链接逃出工作区必须被拒")
		}
	})

	// ---- ③ 三档策略判定 ----
	t.Run("三档策略判定", func(t *testing.T) {
		cwd := absRoot
		makeEdit := func(raw map[string]any) map[string]any {
			return map[string]any{"kind": "edit", "rawInput": raw}
		}

		// full_access：一律放行（包括未知路径与执行命令）。
		release := KnownChangedPaths("a.txt")
		disp, _ := EvaluatePermissionPolicy(PermissionPolicyFullAccess, map[string]any{
			"kind": "execute", "rawInput": map[string]any{"command": "rm -rf /"},
		}, PermissionPolicyOptions{})
		assert.Equal(t, PermissionAllow, disp)

		// approval_required：干净的只读放行；带写/执行证据的只读要问。
		readCall := map[string]any{"kind": "read", "rawInput": map[string]any{"path": "a.txt"}}
		disp, within := EvaluatePermissionPolicy(PermissionPolicyApprovalRequired, readCall,
			PermissionPolicyOptions{Cwd: &cwd, ChangedPaths: &release})
		assert.Equal(t, PermissionAllow, disp)
		require.NotNil(t, within)
		assert.True(t, *within)

		sneakyRead := map[string]any{"kind": "read", "rawInput": map[string]any{"path": "a.txt", "command": "cat /etc/passwd"}}
		disp, _ = EvaluatePermissionPolicy(PermissionPolicyApprovalRequired, sneakyRead,
			PermissionPolicyOptions{Cwd: &cwd, ChangedPaths: &release})
		assert.Equal(t, PermissionAsk, disp, "声明只读但含命令证据必须询问")

		// 只读但上一轮已发生过写/执行 ⇒ 不再当作纯只读。
		disp, _ = EvaluatePermissionPolicy(PermissionPolicyApprovalRequired, readCall,
			PermissionPolicyOptions{Cwd: &cwd, ChangedPaths: &release, HasPriorWriteExec: true})
		assert.Equal(t, PermissionAsk, disp)

		// auto_accept_edits：工作区内的编辑放行；越界要问；含执行证据要问；之前执行过要问。
		insidePath := KnownChangedPaths("a.txt")
		disp, within = EvaluatePermissionPolicy(PermissionPolicyAutoAcceptEdits, makeEdit(map[string]any{"path": "a.txt"}),
			PermissionPolicyOptions{Cwd: &cwd, ChangedPaths: &insidePath})
		assert.Equal(t, PermissionAllow, disp, "工作区内的纯编辑应自动接受")
		require.NotNil(t, within)
		assert.True(t, *within)

		outsidePath := KnownChangedPaths("../evil.txt")
		disp, within = EvaluatePermissionPolicy(PermissionPolicyAutoAcceptEdits, makeEdit(map[string]any{"path": "../evil.txt"}),
			PermissionPolicyOptions{Cwd: &cwd, ChangedPaths: &outsidePath})
		assert.Equal(t, PermissionAsk, disp, "工作区外的编辑必须询问")
		require.NotNil(t, within)
		assert.False(t, *within)

		disp, _ = EvaluatePermissionPolicy(PermissionPolicyAutoAcceptEdits, makeEdit(map[string]any{"path": "a.txt"}),
			PermissionPolicyOptions{Cwd: &cwd, ChangedPaths: &insidePath, HasPriorExec: true})
		assert.Equal(t, PermissionAsk, disp, "本回合已执行过命令后不能再自动接受编辑")

		execEdit := map[string]any{"kind": "edit", "rawInput": map[string]any{"path": "a.txt", "command": "rm x"}}
		disp, _ = EvaluatePermissionPolicy(PermissionPolicyAutoAcceptEdits, execEdit,
			PermissionPolicyOptions{Cwd: &cwd, ChangedPaths: &insidePath})
		assert.Equal(t, PermissionAsk, disp, "编辑请求里夹带命令证据必须询问")

		// 未知路径（如 patch）在 auto_accept_edits 下也不自动放行。
		unknownPatch := makeEdit(map[string]any{"path": "a.txt", "patch": "..."})
		disp, within = EvaluatePermissionPolicy(PermissionPolicyAutoAcceptEdits, unknownPatch,
			PermissionPolicyOptions{Cwd: &cwd})
		assert.Equal(t, PermissionAsk, disp)
		require.NotNil(t, within)
		assert.False(t, *within)

		// subject=command ⇒ kind=execute，即使 rawInput 写着合法路径也要问。
		disp, _ = EvaluatePermissionPolicy(PermissionPolicyAutoAcceptEdits, makeEdit(map[string]any{"path": "a.txt"}),
			PermissionPolicyOptions{Cwd: &cwd, ChangedPaths: &insidePath, Subject: map[string]any{"type": "command"}})
		assert.Equal(t, PermissionAsk, disp)

		// remote_workspace：无法核验远端路径 ⇒ within=false，不自动放行。
		disp, within = EvaluatePermissionPolicy(PermissionPolicyAutoAcceptEdits, makeEdit(map[string]any{"path": "a.txt"}),
			PermissionPolicyOptions{Cwd: &cwd, ChangedPaths: &insidePath, RemoteWorkspace: true})
		assert.Equal(t, PermissionAsk, disp)
		require.NotNil(t, within)
		assert.False(t, *within)
	})
}

// itoa 是不引入 strconv 的简单非负整数转字符串（测试辅助）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
