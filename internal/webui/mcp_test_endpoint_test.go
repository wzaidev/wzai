package webui

// MCP「测试连接」端点的测试。
//
// 关注点三条：
//  1. POST /api/mcp/test 返回**结构化**结果（成功/失败都有明确字段），不 panic；
//  2. 连接失败也要有明确说明（不是空字符串）；
//  3. 参数缺失/服务器名找不到时返回明确的 400，而不是 500 或空响应。

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMCPTestConnectionEndpointReturnsResult 验证测试连接端点返回结构化结果。
func TestMCPTestConnectionEndpointReturnsResult(t *testing.T) {
	h := newHarness(t)

	// 用一个不存在的可执行文件做 stdio 服务器：连接会失败，
	// 但端点仍必须返回结构化结果（而不是 panic 或 500）。
	body := map[string]any{
		"server": map[string]any{
			"name":      "test-server",
			"transport": "stdio",
			"command":   "definitely-not-a-real-mcp-binary-xyz",
		},
	}
	w := doReq(h.router, h.authReq(http.MethodPost, "/api/mcp/test", body))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	resp := decodeJSON(t, w)
	require.Equal(t, true, resp["success"], "端点本身应当正常返回")

	result, ok := resp["result"].(map[string]any)
	require.True(t, ok, "必须返回结构化的 result 对象")
	// 结构化结果的字段是固定的：成功/失败都有明确字段。
	require.Contains(t, result, "success", "结果里必须有 success 字段")
	require.Contains(t, result, "error", "结果里必须有 error 字段")
	require.Contains(t, result, "protocol_version", "结果里必须有 protocol_version 字段")
	require.Contains(t, result, "tools", "结果里必须有 tools 字段")

	// 连接失败：success 为 false，且错误说明非空。
	require.Equal(t, false, result["success"], "连不上的服务器应当报告失败")
	errorText, _ := result["error"].(string)
	require.NotEmpty(t, errorText, "失败时必须给出明确的错误说明")
}

// TestMCPTestConnectionEndpointRejectsBadRequest 验证参数不合法时的明确报错。
func TestMCPTestConnectionEndpointRejectsBadRequest(t *testing.T) {
	h := newHarness(t)

	// 1) 找不到的服务器名。
	w := doReq(h.router, h.authReq(http.MethodPost, "/api/mcp/test",
		map[string]any{"name": "no-such-server"}))
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	resp := decodeJSON(t, w)
	require.Equal(t, "server_not_found", resp["error"])

	// 2) 什么都没给。
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/mcp/test", nil))
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	resp = decodeJSON(t, w)
	require.Equal(t, "missing_server", resp["error"])

	// 3) 错误信息要能指导用户怎么改。
	message, _ := resp["message"].(string)
	assert.Contains(t, message, "server", "错误说明里应指出要提供服务器名或草稿配置")
}
