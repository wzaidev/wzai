package mcp

// MCP **成功路径**的脱敏护栏。
//
// 背景：MCP 服务器是第三方进程，它返回的**正常结果**里同样可能夹带凭据
// （连接串、token、带凭据的 URL、检索到的密钥……）⇒ 成功路径漏打码 ⇒
// 凭据直接进模型上下文 ✗（错误路径早就打码了 ⇒ 两条路径必须同口径 ✓）。
//
// 关注点三条：
//  1. 成功路径回灌的内容里**不能残留凭据** ✓（文本块 + 结构化内容 ✓）；
//  2. 脱敏**不能破坏 JSON 结构** ✓（结构化结果被原样回灌给模型 ⇒
//     键名/层级/数字必须原样保留 ⇒ 否则模型拿到的是垃圾 ✗）；
//  3. 普通内容**逐字不变** ✓（脱敏不许制造噪音 ✗）。

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMCPSuccessPathResultIsRedacted 表驱动验证：MCP 成功路径回灌的
// 内容里不能残留凭据（文本块与结构化内容都要打码 ✓）。
func TestMCPSuccessPathResultIsRedacted(t *testing.T) {
	cases := []struct {
		name       string
		text       string
		structured map[string]any
		secret     string
	}{
		{
			name:   "文本块里的 token 赋值",
			text:   "连接成功，token=abcdef123456 已保存",
			secret: "abcdef123456",
		},
		{
			name:   "文本块里的 Authorization 头",
			text:   "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload-part",
			secret: "eyJhbGciOiJIUzI1NiJ9.payload-part",
		},
		{
			name:   "文本块里的 sk- 密钥",
			text:   "上游返回 sk-livekey1234567890abcdef",
			secret: "sk-livekey1234567890abcdef",
		},
		{
			name:       "结构化内容里的 token 字段",
			text:       "ok",
			structured: map[string]any{"token": "structured-secret-value"},
			secret:     "structured-secret-value",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := newFakeConnection(t, "server-a", []Tool{{Name: "search"}}, nil, nil)
			caller, ok := conn.callerForTest().(*fakeCaller)
			require.True(t, ok)
			caller.on(MethodToolsCall, func(json.RawMessage) (any, error) {
				return ToolsCallResult{
					Content:           []ContentBlock{{Type: "text", Text: tc.text}},
					StructuredContent: tc.structured,
				}, nil
			})

			ctx, cancel := newTestContext()
			defer cancel()

			result, err := conn.CallTool(ctx, "search", nil)
			require.NoError(t, err)
			require.True(t, result.Success, "这一组用例走的是成功路径")

			assert.NotContains(t, result.Content, tc.secret, "成功路径的正文里不能残留凭据")
			assert.NotContains(t, result.HistoryContent(), tc.secret, "回灌给模型的内容里不能残留凭据")

			if len(tc.structured) > 0 {
				raw, err := json.Marshal(result.StructuredContent)
				require.NoError(t, err)
				assert.NotContains(t, string(raw), tc.secret, "结构化内容里不能残留凭据")
			}
		})
	}
}

// TestMCPSuccessPathKeepsStructureAndPlainText 表驱动验证：
//  1. 结构化结果的**键名与层级**不被脱敏改动 ✓；
//  2. 普通内容**逐字不变** ✓（不许制造噪音 ✗）。
func TestMCPSuccessPathKeepsStructureAndPlainText(t *testing.T) {
	cases := []struct {
		name       string
		text       string
		structured map[string]any
	}{
		{
			name: "普通文本逐字不变",
			text: "MCP 工具 'search' 执行完成：共 3 条结果",
		},
		{
			name: "结构化结果的键名与层级不变",
			text: "ok",
			structured: map[string]any{
				"items": []any{map[string]any{"id": 7, "name": "alpha"}},
				"total": 1,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := newFakeConnection(t, "server-a", []Tool{{Name: "search"}}, nil, nil)
			caller, ok := conn.callerForTest().(*fakeCaller)
			require.True(t, ok)
			caller.on(MethodToolsCall, func(json.RawMessage) (any, error) {
				return ToolsCallResult{
					Content:           []ContentBlock{{Type: "text", Text: tc.text}},
					StructuredContent: tc.structured,
				}, nil
			})

			ctx, cancel := newTestContext()
			defer cancel()

			result, err := conn.CallTool(ctx, "search", nil)
			require.NoError(t, err)
			require.True(t, result.Success, "这一组用例走的是成功路径")

			assert.Equal(t, tc.text, result.Content, "没有凭据的正文必须逐字不变")

			if len(tc.structured) == 0 {
				return
			}
			raw, err := json.Marshal(result.StructuredContent)
			require.NoError(t, err)
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(raw, &decoded), "结构化结果必须仍然是合法 JSON")
			assert.Contains(t, decoded, "items", "键名必须保留")
			assert.Contains(t, decoded, "total", "键名必须保留")
			assert.EqualValues(t, 1, decoded["total"], "数字值必须仍然是数字（结构不能被改坏）")
			items, ok := decoded["items"].([]any)
			require.True(t, ok, "数组层级必须保留")
			require.Len(t, items, 1)
			first, ok := items[0].(map[string]any)
			require.True(t, ok, "对象层级必须保留")
			assert.Equal(t, "alpha", first["name"], "字符串值不能被改坏")
			assert.EqualValues(t, 7, first["id"], "数字值不能被改坏")
		})
	}
}
