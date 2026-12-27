package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 辅助函数的移植回归测试：
// BuildMCPServerMount / extractBearerToken / ResolveResumeMethod / FormatACPError。

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestACPMountHelpers(t *testing.T) {
	// ---- ① extractBearerToken ----
	httpMount := map[string]any{
		"type": "http",
		"url":  "http://127.0.0.1:1234/mcp",
		"headers": []any{
			"skip-me",
			map[string]any{"name": "X-Other", "value": "v"},
			map[string]any{"name": "Authorization", "value": "  bEaReR   secret-token  "},
		},
	}
	assert.Equal(t, "secret-token", extractBearerToken(httpMount))
	assert.Equal(t, "", extractBearerToken(map[string]any{"type": "http"}))
	assert.Equal(t, "", extractBearerToken(map[string]any{"headers": "not-a-list"}))
	assert.Equal(t, "Basic xyz", extractBearerToken(map[string]any{
		"headers": []map[string]any{{"name": "authorization", "value": " Basic xyz "}},
	}))
	assert.Equal(t, "raw-token", extractBearerToken(map[string]any{
		"headers": []any{map[string]any{"name": "AUTHORIZATION", "value": " raw-token "}},
	}))
	// 非字符串 name/value 忽略。
	assert.Equal(t, "", extractBearerToken(map[string]any{
		"headers": []any{
			map[string]any{"name": 123, "value": "x"},
			map[string]any{"name": "authorization", "value": 456},
		},
	}))

	// ---- ② BuildMCPServerMount ----
	// 非 http mount 直接浅拷贝返回。
	stdioMount := map[string]any{"type": "stdio", "command": "x", "args": []string{"a"}}
	out, err := BuildMCPServerMount(map[string]any{}, stdioMount, "", "/bin/wzai")
	require.NoError(t, err)
	assert.Equal(t, stdioMount, out)
	out["new-key"] = "v"
	_, leaked := stdioMount["new-key"]
	assert.False(t, leaked, "返回的应是浅拷贝，修改不得影响入参")
	// nil http mount 返回空 map。
	out, err = BuildMCPServerMount(nil, nil, "", "")
	require.NoError(t, err)
	assert.Empty(t, out)

	// 对端声明 mcpCapabilities.http=true ⇒ 直接复用 HTTP mount。
	out, err = BuildMCPServerMount(
		map[string]any{"mcpCapabilities": map[string]any{"http": true}},
		httpMount, "", "/bin/wzai",
	)
	require.NoError(t, err)
	assert.Equal(t, httpMount, out)
	out["url"] = "changed"
	assert.Equal(t, "http://127.0.0.1:1234/mcp", httpMount["url"])

	// 未声明 HTTP 能力且配置了远程目录 ⇒ 报错。
	_, err = BuildMCPServerMount(
		map[string]any{"mcpCapabilities": map[string]any{"http": false}},
		httpMount, "/srv/remote", "/bin/wzai",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未声明 HTTP MCP 能力")
	assert.Contains(t, err.Error(), "远程工作目录")

	// URL 缺失 ⇒ 报错。
	_, err = BuildMCPServerMount(
		map[string]any{},
		map[string]any{"type": "http", "url": "   "}, "", "/bin/wzai",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "服务地址缺失")

	// 本机 stdio↔HTTP 桥接挂载（wzai 形态：当前可执行文件 + mcp-stdio-bridge 子命令）。
	out, err = BuildMCPServerMount(
		map[string]any{},
		map[string]any{
			"type": "http",
			"name": "custom-name",
			"url":  " http://127.0.0.1:4321/mcp ",
			"headers": []any{
				map[string]any{"name": "Authorization", "value": "Bearer tok-123"},
			},
		},
		"", "/opt/wzai/wzai",
	)
	require.NoError(t, err)
	assert.Equal(t, "custom-name", out["name"])
	assert.Equal(t, "/opt/wzai/wzai", out["command"])
	assert.Equal(t, []string{"mcp-stdio-bridge"}, out["args"])
	env, ok := out["env"].([]map[string]string)
	require.True(t, ok)
	assert.Equal(t, []map[string]string{
		{"name": EnvMCPBridgeURL, "value": "http://127.0.0.1:4321/mcp"},
		{"name": EnvMCPBridgeToken, "value": "tok-123"},
	}, env)

	// 默认 name=maibot-agent；executable 为空时取 os.Executable()。
	out, err = BuildMCPServerMount(
		map[string]any{"mcpCapabilities": map[string]any{"http": false}},
		map[string]any{"type": "http", "url": "http://127.0.0.1:1/mcp"},
		"", "",
	)
	require.NoError(t, err)
	assert.Equal(t, "maibot-agent", out["name"])
	exe, exeErr := os.Executable()
	if exeErr == nil && exe != "" {
		assert.Equal(t, exe, out["command"])
	} else {
		assert.Equal(t, "wzai", out["command"])
	}
}

func TestACPResumeAndErrorFormatting(t *testing.T) {
	// ---- ① ResolveResumeMethod ----
	assert.Equal(t, "", ResolveResumeMethod(nil))
	assert.Equal(t, "", ResolveResumeMethod(map[string]any{}))
	assert.Equal(t, "", ResolveResumeMethod(map[string]any{"loadSession": "true"}))
	assert.Equal(t, "load", ResolveResumeMethod(map[string]any{"loadSession": true}))
	assert.Equal(t, "load", ResolveResumeMethod(map[string]any{
		"sessionCapabilities": map[string]any{"resume": nil},
		"loadSession":         true,
	}))
	assert.Equal(t, "resume", ResolveResumeMethod(map[string]any{
		"sessionCapabilities": map[string]any{"resume": map[string]any{}},
		"loadSession":         true,
	}))
	assert.Equal(t, "resume", ResolveResumeMethod(map[string]any{
		"sessionCapabilities": map[string]json.RawMessage{"resume": json.RawMessage(`{"ok":true}`)},
	}))
	assert.Equal(t, "load", ResolveResumeMethod(map[string]any{
		"sessionCapabilities": map[string]json.RawMessage{"resume": json.RawMessage(`null`)},
		"loadSession":         true,
	}))

	// ---- ② FormatACPError 非认证错误 ----
	plain := FormatACPError(map[string]any{
		"code":    -32601,
		"message": "方法不存在",
	}, nil)
	assert.Equal(t, `ACP: {"code":-32601,"message":"方法不存在"}`, plain)

	plain = FormatACPError(map[string]any{
		"code": json.Number("-32602"),
		"data": map[string]any{"expr": "a<b&c>d", "msg": "中文"},
	}, nil)
	assert.Contains(t, plain, `"expr":"a<b&c>d"`, "不得转义 HTML 字符")
	assert.Contains(t, plain, `"msg":"中文"`, "不得转义非 ASCII")

	// ---- ③ FormatACPError 认证错误（-32000）----
	authErr := map[string]any{
		"code":    float64(ACPAuthRequiredCode),
		"message": " token expired ",
		"data": map[string]any{
			"hint":        "h1 ",
			"details":     " d1",
			"description": "   ",
			"other":       "ignored",
		},
	}
	authMethods := []any{
		map[string]any{
			"name": "dsh login",
			"vars": []any{
				map[string]any{"name": "DSH_TOKEN"},
				map[string]any{"name": "  "},
				"bad",
				map[string]any{"name": 123},
			},
		},
		map[string]any{"id": "device"},
		map[string]any{"vars": []any{map[string]any{"name": " API_KEY "}}},
		"not-a-method",
	}
	got := FormatACPError(authErr, authMethods)
	assert.Equal(t,
		"外部 Agent 需要身份认证（ACP -32000）：token expired（h1；d1）。"+
			"请在外部 Agent CLI 中先完成登录，或检查认证配置（支持方式：dsh login（环境变量：DSH_TOKEN） / device / 环境变量 API_KEY）。",
		got)

	// 无 message / data / methods 时使用默认文案。
	got = FormatACPError(map[string]any{"code": int64(ACPAuthRequiredCode)}, nil)
	assert.Equal(t,
		"外部 Agent 需要身份认证（ACP -32000）：需要身份认证。请先在外部 Agent CLI 中完成登录或配置 API Key 后重试。",
		got)

	// data 非 dict 忽略；code 为字符串也按非认证错误处理。
	assert.Equal(t, `ACP: {"code":"-32000"}`, FormatACPError(map[string]any{"code": "-32000"}, nil))
}
