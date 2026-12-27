package subagent

// 本文件钉住「子代理的结论离开子进程前必须脱敏」。
//
// 背景：Hermes 明确要求「产出离开子进程前必须脱敏」
// （`tools/delegation_redaction.py:6-13`、`tools/delegate_tool_results.py:409-428`）✓ ——
// 子代理的产出可能**原样**包含它读到的凭据（技能正文 ✓、笔记 ✓、工具输出 ✓）⇒
// 不脱敏就进主上下文 ⇒ 凭据进了**模型的上下文** ✗✗。
//
// ⇒ 修法极小：产出结论的那一处跑一次现成的脱敏 ✓（`contracts.RedactSensitive` ✓ ——
// §140 已把实现上移到共享层 ✓ ⇒ 这里不用再复制一份 ✓ ✓）。

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSubagentConclusionIsRedacted 验证：
// 结论里的凭据在**离开子进程前**就被打码 ✓。
func TestSubagentConclusionIsRedacted(t *testing.T) {
	caller := func(ctx context.Context, history []string, toolsAvailable bool) (RoundResult, error) {
		return RoundResult{Content: "查到的结果：请求 https://api.example.com/v1?api_key=SECRET_VALUE 成功"}, nil
	}
	executor := func(ctx context.Context, call ToolCall) (string, bool, error) {
		return "", true, nil
	}

	conclusion, _ := RunRounds(context.Background(), "查", 5, caller, executor)
	assert.NotContains(t, conclusion, "SECRET_VALUE",
		"子代理结论里的凭据必须在离开子进程前打码（否则它会进模型上下文）")
	assert.Contains(t, conclusion, "REDACTED", "应当用统一占位符替换")
	assert.Contains(t, conclusion, "api.example.com", "上下文要保留（排查需要）")
}

// TestSafeConclusionIsUnchanged 验证：
// 普通结论**逐字不变** ✓ —— 脱敏不能把正常内容也改掉 ✓。
func TestSafeConclusionIsUnchanged(t *testing.T) {
	const text = "今天北京晴，26 度，适合出门。"
	caller := func(ctx context.Context, history []string, toolsAvailable bool) (RoundResult, error) {
		return RoundResult{Content: text}, nil
	}
	executor := func(ctx context.Context, call ToolCall) (string, bool, error) {
		return "", true, nil
	}

	conclusion, _ := RunRounds(context.Background(), "查天气", 5, caller, executor)
	assert.Equal(t, text, strings.TrimSpace(conclusion),
		"不含凭据的结论必须逐字不变（脱敏不能误伤正常内容）")
}
