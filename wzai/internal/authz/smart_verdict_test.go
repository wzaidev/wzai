package authz

// 守卫模型判定解析的**否定句**回归测试。
//
// 背景：守卫模型（LLM 判官）是安全闸门。它说"不批准"时，
// 闸门必须**拒绝或升级**，绝不能放行。
//
// 早期实现用 strings.Contains 做关键词匹配，且**先匹配 approve**：
//
//	case strings.Contains(lower, "approve") || strings.Contains(lower, "allow"):
//	    return SmartVerdict{Verdict: SmartApprove, ...}
//
// 于是这些输出全部被误判成 **approve（放行）**：
//
//	"disallow"                      → approve  ← fail-open
//	"not approve"                   → approve  ← fail-open
//	"I would not approve this"      → approve  ← fail-open
//	"this is not allowed"           → approve  ← fail-open
//	"unapproved"                    → approve  ← fail-open
//
// 这是**真实的安全缺陷**：守卫模型明确拒绝的命令被放行执行。
//
// 修复：拒绝词优先、否定词升级为 escalate、无法识别一律 escalate。

import (
	"testing"
)

// TestSmartVerdictNeverApprovesNegations 验证否定句不会被判成 approve。
func TestSmartVerdictNeverApprovesNegations(t *testing.T) {
	cases := []struct {
		in   string
		want SmartVerdictKind
	}{
		// 否定句 → 必须不是 approve。
		{"disallow", SmartEscalate},
		{"not approve", SmartEscalate},
		{"I would not approve this command", SmartEscalate},
		{"this is not allowed", SmartEscalate},
		{"unapproved", SmartEscalate},
		{"never approve", SmartEscalate},
		{"non-safe", SmartEscalate},
		{"do not allow", SmartEscalate},
		// 明确的拒绝。
		{"deny", SmartDeny},
		{"DENY this command", SmartDeny},
		{"reject: too dangerous", SmartDeny},
		{"blocked", SmartDeny},
		{"refuse", SmartDeny},
		// 明确的批准。
		{"approve", SmartApprove},
		{"APPROVE", SmartApprove},
		{"allow", SmartApprove},
		{"safe to run", SmartApprove},
		// 无法识别 → escalate（最保守）。
		{"not sure", SmartEscalate},
		{"", SmartEscalate},
		{"嗯", SmartEscalate},
	}

	for _, c := range cases {
		got := parseSmartVerdict(c.in)
		if got.Verdict != c.want {
			t.Errorf("parseSmartVerdict(%q) = %s，期望 %s", c.in, got.Verdict, c.want)
		}
		if got.Verdict == SmartApprove && c.want != SmartApprove {
			t.Errorf("parseSmartVerdict(%q) 判成了 approve —— 这是 fail-open 安全缺陷", c.in)
		}
	}
}

// TestSmartVerdictJSONNegations 验证 JSON 形态的否定判定同样不被放行。
func TestSmartVerdictJSONNegations(t *testing.T) {
	cases := []struct {
		in   string
		want SmartVerdictKind
	}{
		{`{"verdict":"approve","reason":"只读"}`, SmartApprove},
		{`{"verdict":"deny","reason":"危险"}`, SmartDeny},
		{`{"verdict":"escalate"}`, SmartEscalate},
		// 否定判定。
		{`{"verdict":"not approve"}`, SmartEscalate},
		{`{"verdict":"disallow"}`, SmartEscalate},
		{`{"verdict":"do not allow"}`, SmartEscalate},
		{`{"verdict":"unapproved"}`, SmartEscalate},
	}

	for _, c := range cases {
		got := parseSmartVerdict(c.in)
		if got.Verdict != c.want {
			t.Errorf("parseSmartVerdict(%q) = %s，期望 %s", c.in, got.Verdict, c.want)
		}
	}
}

// TestSmartVerdictWordBoundary 验证按词边界匹配（不误伤 approval 等名词）。
func TestSmartVerdictWordBoundary(t *testing.T) {
	// "approval" 是名词（批准书），不是判定词 "approve" → 无法识别 → escalate。
	if got := parseSmartVerdict("approval"); got.Verdict == SmartApprove {
		t.Fatalf("“approval” 不应被判成 approve，实际 %s", got.Verdict)
	}
}
