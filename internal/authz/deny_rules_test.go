package authz

// 本文件钉住「用户级永禁规则」的行为。
//
// 对应 Hermes 的 `approvals.deny`（`tools/approval_floors.py:23-51`）：
// 用户可以写下「永远不许跑」的命令模式，
// 而且这条规则**排在闸门之前** ——
// 硬线之后、允许列表之前、模式判断之前 ⇒
// **Yolo / mode=off / 已批准 / 永久允许列表都绕不过它**。
//
// 这条能力在 Go 侧此前**完全没有**：
// ModeDeny 只挡「非 Safe」命令，而且 Yolo 会**整体绕过**它；
// 于是「我永远不许跑 rm -rf」这件事**没有地方能表达**。

import (
	"context"
	"testing"
)

// TestUserDenyRuleRejectsAndCannotBeBypassed 验证：
// 命中用户级禁止规则 ⇒ 拒绝，且**任何**绕过手段都绕不过。
func TestUserDenyRuleRejectsAndCannotBeBypassed(t *testing.T) {
	ctx := context.Background()

	g := newTestGate(t, ApprovalOptions{
		Mode: ModeAsk, AutoApproveSafe: true, AskWait: 0,
		DenyRules: []string{"rm -rf *"},
	})

	// 1. 命中 ⇒ 拒绝，来源是 user_deny。
	d := g.ApproveCommand(ctx, "s1", "run_command", "rm -rf /tmp/x", "")
	if d.Approved {
		t.Fatalf("命中用户级禁止规则的命令必须被拒绝，实际：%+v", d)
	}
	if d.Source != "user_deny" {
		t.Fatalf("拒绝来源应为 user_deny，实际：%+v", d)
	}
	if d.Reason == "" {
		t.Fatalf("拒绝必须给出理由，操作员要看懂为什么：%+v", d)
	}

	// 2. Yolo 绕不过（Hermes 的 user_deny 明确「not even with --yolo」）。
	yolo := newTestGate(t, ApprovalOptions{
		Mode: ModeAsk, AutoApproveSafe: true, AskWait: 0,
		DenyRules: []string{"rm -rf *"},
	})
	yolo.SetSessionYolo("s2", true)
	if d := yolo.ApproveCommand(ctx, "s2", "run_command", "rm -rf /tmp/x", ""); d.Approved {
		t.Fatalf("Yolo 绕不过用户级禁止规则，实际：%+v", d)
	}

	// 3. 永久允许列表绕不过（deny 排在 allowlist **之前**）。
	if _, err := g.AddPermanent("rm -rf /tmp/x"); err != nil {
		t.Fatalf("AddPermanent 出错: %v", err)
	}
	if d := g.ApproveCommand(ctx, "s1", "run_command", "rm -rf /tmp/x", ""); d.Approved {
		t.Fatalf("永久允许列表绕不过用户级禁止规则，实际：%+v", d)
	}

	// 4. mode=off 绕不过。
	off := newTestGate(t, ApprovalOptions{
		Mode: ModeYolo, AutoApproveSafe: true, AskWait: 0,
		DenyRules: []string{"rm -rf *"},
	})
	if d := off.ApproveCommand(ctx, "s3", "run_command", "rm -rf /tmp/x", ""); d.Approved {
		t.Fatalf("mode=off 绕不过用户级禁止规则，实际：%+v", d)
	}

	// 5. **不**命中的命令照常走审批（不能把闸门整体堵死）。
	d = g.ApproveCommand(ctx, "s1", "run_command", "cp a b", "")
	if d.Approved {
		t.Fatalf("不命中的命令不应被用户级规则拦下，实际：%+v", d)
	}
	if d.Source != "pending" {
		t.Fatalf("不命中的命令应当照常进入人工审批（Source=pending），实际：%+v", d)
	}
}

// TestDenyGlobPatternMatching 验证禁止规则的 glob 语义。
func TestDenyGlobPatternMatching(t *testing.T) {
	cases := []struct {
		pattern string
		input   string
		want    bool
		why     string
	}{
		{"rm -rf *", "rm -rf /tmp/x", true, "`*` 必须能跨越 `/`（匹配的是整条命令，不是路径的一层）"},
		{"rm -rf *", "rm -rf x", true, "`*` 匹配任意后缀"},
		{"rm -rf *", "rm -rfx", false, "模式里的空格是字面量 —— `rm -rfx` 不是 `rm -rf ` 开头"},
		{"rm -rf *", "cp -rf x", false, "前缀不匹配"},
		{"rm *", "rm a/b/c", true, "`*` 必须能跨越 `/`"},
		{"rm ?", "rm a", true, "`?` 匹配任意单个字符"},
		{"rm ?", "rm ab", false, "`?` 只匹配一个字符"},
		{"*", "anything at all", true, "单个 `*` 匹配一切"},
		{"chmod 777 /etc/*", "chmod 777 /etc/nginx", true, "带路径前缀的模式"},
		{"chmod 777 /etc/*", "chmod 777 /srv/nginx", false, "路径前缀不匹配"},
		{"", "rm -rf x", false, "空模式按「没配」处理，不应拦下任何命令"},
	}
	for _, tc := range cases {
		t.Run(tc.pattern+"|"+tc.input, func(t *testing.T) {
			got := matchGlobPattern(tc.pattern, tc.input)
			if got != tc.want {
				t.Fatalf("matchGlobPattern(%q, %q) = %v，期望 %v（%s）", tc.pattern, tc.input, got, tc.want, tc.why)
			}
		})
	}

	// 大小写不敏感是在**闸门层**做的（两侧都转小写后再匹配），
	// 所以这里从闸门入口验证，而不是从裸匹配函数验证。
	ci := newTestGate(t, ApprovalOptions{
		Mode: ModeAsk, AutoApproveSafe: true, AskWait: 0,
		DenyRules: []string{"RM -RF *"},
	})
	if d := ci.ApproveCommand(context.Background(), "ci", "run_command", "rm -rf /tmp/x", ""); d.Approved {
		t.Fatalf("禁止规则的大小写不应影响匹配（Windows 上命令名不区分大小写），实际：%+v", d)
	}
}
