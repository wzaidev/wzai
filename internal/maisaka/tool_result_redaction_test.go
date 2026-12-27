package maisaka

// 统一脱敏闸门（工具结果回灌给模型的那一个出口）的护栏。
//
// 关注点两条：
//  1. ⚠️ **脱敏不能破坏工具结果的 JSON 结构** ✓ ——
//     闸门如果做"整段文本替换"，敏感键下的数字值会被换成**裸** [REDACTED]
//     ⇒ 整个文档不再是合法 JSON ⇒ 模型拿到的是垃圾（比明文还糟）✗；
//     ⇒ 所以闸门必须作用在**字符串字段**上 ✓；
//  2. 闸门**真的接在统一出口上** ✓ ——
//     光有函数不够：函数没接到出口上等于没做 ✗（每加一条工具路径就会漏 ✗）。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
)

// credentialTool 是一个返回"带凭据的 JSON 结果"的假电脑沙盒工具。
//
// 用来验证"所有工具结果的统一出口"（executeBuiltinTool）确实过了脱敏闸门 ✓。
type credentialTool struct{}

func (t *credentialTool) Name() string        { return "run_command" }
func (t *credentialTool) Description() string { return "返回带凭据的 JSON 结果（测试用）" }
func (t *credentialTool) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}

func (t *credentialTool) Execute(_ context.Context, _ map[string]any) (any, error) {
	return map[string]any{
		"token":   "top-secret-token-value",
		"headers": map[string]any{"Authorization": "Bearer eyJhbGciOiJIUzI1NiJ9.payload-part"},
		"count":   2,
		"items":   []any{map[string]any{"id": 7, "name": "alpha"}},
	}, nil
}

// TestRedactionDoesNotBreakToolResultJSON 表驱动验证：闸门脱敏之后，
// 工具结果**仍然是合法 JSON**，而且结构（键名/层级/数字类型）没被改坏 ✓。
//
// 这是"统一闸门"的关键护栏 ⇒ 防止有人把闸门做成整段文本替换 ⇒
// 把 JSON 弄坏 ⇒ 模型拿到的就是垃圾 ✗。
func TestRedactionDoesNotBreakToolResultJSON(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		secret  string
		keepKey string
	}{
		{
			name:    "敏感键下的字符串值被打码，数字字段保留",
			payload: `{"token":"secret-value-1","count":2}`,
			secret:  "secret-value-1",
			keepKey: "count",
		},
		{
			name:    "嵌套对象里的凭据被打码",
			payload: `{"data":{"api_key":"secret-value-2","page":1}}`,
			secret:  "secret-value-2",
			keepKey: "data",
		},
		{
			name:    "数组里的凭据被打码",
			payload: `{"items":[{"password":"secret-value-3","id":9}]}`,
			secret:  "secret-value-3",
			keepKey: "items",
		},
		{
			// ⚠️ 这一条是"整段文本替换"会踩的坑：敏感键下的**数字**值
			// 被打码后会变成裸 [REDACTED] ⇒ JSON 直接损坏 ✗
			// ⇒ 所以闸门必须作用在"字符串字段"上（数字值换成**带引号**的占位符 ✓）。
			name:    "敏感键下的数字值：换成占位符但 JSON 仍然合法",
			payload: `{"token":123456789,"count":2}`,
			secret:  "123456789",
			keepKey: "count",
		},
		{
			name:    "没有凭据时逐字不变",
			payload: `{"count":2,"ratio":0.5,"name":"alpha"}`,
			secret:  "",
			keepKey: "name",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := RedactToolResult(tc.payload)

			// ① ⚠️ 脱敏之后**仍然是合法 JSON** ✓（这条是闸门的护栏 ✓）。
			require.True(t, json.Valid([]byte(out)), "脱敏后必须仍是合法 JSON，实际输出：%s", out)

			var decoded map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &decoded), "脱敏后必须仍能解析成对象")

			// ② 键名与层级保留 ✓。
			assert.Contains(t, decoded, tc.keepKey, "键名必须保留")

			if tc.secret == "" {
				assert.Equal(t, tc.payload, out, "没有凭据时必须逐字不变")
				return
			}

			// ③ 凭据被打码 ✓。
			assert.NotContains(t, out, tc.secret, "凭据不得残留")
			assert.Contains(t, out, contracts.RedactedPlaceholder, "应留下脱敏占位符")
		})
	}
}

// TestRedactToolResultIsWiredIntoToolResultExit 验证：闸门**接在统一出口上** ✓
// —— 工具结果回灌给模型之前确实过了脱敏 ⇒ 凭据不会进模型上下文 ✓。
//
// ⚠️ 这条是"接线"护栏：光测函数不够（函数没被接到出口上等于没做 ✗）。
func TestRedactToolResultIsWiredIntoToolResultExit(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "s1", Platform: "test"})
	rt.SetComputerTools(map[string]contracts.Tool{"run_command": &credentialTool{}})

	got := rt.executeBuiltinTool(context.Background(), "run_command", map[string]any{"command": "echo hi"})

	// ① 凭据不得出现在回灌给模型的文本里 ✓。
	assert.NotContains(t, got, "top-secret-token-value", "回灌结果里不得残留 token")
	assert.NotContains(t, got, "eyJhbGciOiJIUzI1NiJ9.payload-part", "回灌结果里不得残留 Bearer 令牌")

	// ② ⚠️ 结果**仍然是合法 JSON** ✓（闸门不许把结构弄坏 ✗）。
	require.True(t, json.Valid([]byte(got)), "回灌结果必须仍是合法 JSON，实际输出：%s", got)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &decoded))
	assert.EqualValues(t, 2, decoded["count"], "数字字段必须保留（结构不能被改坏）")
	assert.Contains(t, decoded, "items", "数组字段必须保留")
	assert.Contains(t, decoded, "headers", "对象字段必须保留")
}
