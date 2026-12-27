package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 中与连接无关的协议辅助函数：
//   - build_mcp_server_mount：按对端 mcpCapabilities 选择 HTTP 直连或 stdio 桥接
//   - _extract_bearer_token
//   - resolve_resume_method：优先 session/resume，其次 session/load
//   - format_acp_error：认证错误 -32000 的人话说明
//
// 其中 stdio 桥接命令按 wzai 形态改为当前可执行文件的 mcp-stdio-bridge 子命令，
// 环境变量使用 WZAI_MCP_BRIDGE_URL / WZAI_MCP_BRIDGE_TOKEN。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ACPAuthRequiredCode 是 ACP 认证失败的标准 JSON-RPC 错误码。
const ACPAuthRequiredCode = -32000

// MCPBridgeSubcommand 是本机 stdio↔HTTP MCP 桥接子命令名。
const MCPBridgeSubcommand = "mcp-stdio-bridge"

// extractBearerToken 从 http mount 的 headers 中提取 Authorization 值。
// 若以 "bearer " 开头（忽略大小写）则去掉该前缀；否则原样 trim 返回。
func extractBearerToken(httpMount map[string]any) string {
	rawHeaders, ok := httpMount["headers"]
	if !ok {
		return ""
	}
	headers, ok := asAnySlice(rawHeaders)
	if !ok {
		return ""
	}
	for _, rawItem := range headers {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		name, _ := item["name"].(string)
		value, _ := item["value"].(string)
		if strings.ToLower(name) == "authorization" {
			stripped := strings.TrimSpace(value)
			if strings.HasPrefix(strings.ToLower(stripped), "bearer ") {
				return strings.TrimSpace(stripped[7:])
			}
			return stripped
		}
	}
	return ""
}

// BuildMCPServerMount 根据外部 Agent 的 mcpCapabilities 自动选择 HTTP 直连或
// 本机 stdio↔HTTP 桥接挂载。
//
// executable 为空时使用 os.Executable()。若 httpMount 不是 type=http，返回浅拷贝；
// 对端声明 mcpCapabilities.http=true 时返回浅拷贝。
func BuildMCPServerMount(
	capabilities map[string]any,
	httpMount map[string]any,
	remoteCwd string,
	executable string,
) (map[string]any, error) {
	copyMount := func(src map[string]any) map[string]any {
		out := make(map[string]any, len(src))
		for k, v := range src {
			out[k] = v
		}
		return out
	}
	if httpMount == nil {
		return map[string]any{}, nil
	}
	if typ, _ := httpMount["type"].(string); typ != "http" {
		return copyMount(httpMount), nil
	}
	if mcpCaps, ok := capabilities["mcpCapabilities"].(map[string]any); ok {
		if httpEnabled, ok := mcpCaps["http"].(bool); ok && httpEnabled {
			return copyMount(httpMount), nil
		}
	}
	if remoteCwd != "" {
		return nil, errors.New("外部 Agent 未声明 HTTP MCP 能力，且已配置远程工作目录，无法使用本机 stdio MCP 桥接挂载麦麦工具")
	}
	url := strings.TrimSpace(anyToString(httpMount["url"]))
	if url == "" {
		return nil, errors.New("麦麦 MCP 服务地址缺失，无法构造 stdio 桥接挂载")
	}
	token := extractBearerToken(httpMount)
	name := strings.TrimSpace(anyToString(httpMount["name"]))
	if name == "" {
		name = "maibot-agent"
	}
	if executable == "" {
		if exe, err := os.Executable(); err == nil && exe != "" {
			executable = exe
		} else {
			executable = "wzai"
		}
	}
	return map[string]any{
		"name":    name,
		"command": executable,
		"args":    []string{MCPBridgeSubcommand},
		"env": []map[string]string{
			{"name": EnvMCPBridgeURL, "value": url},
			{"name": EnvMCPBridgeToken, "value": token},
		},
	}, nil
}

// ResolveResumeMethod 根据对端 ACP 能力声明选择会话恢复方法：
// 优先 session/resume，其次 session/load；都不支持返回空字符串。
//
// capabilities 是 initialize 返回的 agentCapabilities（含可选 loadSession）。
func ResolveResumeMethod(capabilities map[string]any) string {
	if capabilities == nil {
		return ""
	}
	switch sessionCaps := capabilities["sessionCapabilities"].(type) {
	case map[string]any:
		if v, exists := sessionCaps["resume"]; exists && v != nil {
			return "resume"
		}
	case map[string]json.RawMessage:
		if v, exists := sessionCaps["resume"]; exists && v != nil {
			if trimmed := bytes.TrimSpace(v); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
				return "resume"
			}
		}
	}
	if load, ok := capabilities["loadSession"].(bool); ok && load {
		return "load"
	}
	return ""
}

// anyToString 近似 Python str(value)：字符串原样，nil 为空，数字/布尔转文本。
func anyToString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		if v {
			return "True"
		}
		return "False"
	case float64:
		return fmt.Sprintf("%v", v)
	case float32:
		return fmt.Sprintf("%v", v)
	case int:
		return fmt.Sprintf("%d", v)
	case int64:
		return fmt.Sprintf("%d", v)
	case int32:
		return fmt.Sprintf("%d", v)
	case uint64:
		return fmt.Sprintf("%d", v)
	default:
		return fmt.Sprint(v)
	}
}

// anyToInt 将 JSON 解出的数字（int/float64/json.Number）转 int，用于错误码比较。
func anyToInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case int32:
		return int(v), true
	case float64:
		return int(v), true
	case float32:
		return int(v), true
	case json.Number:
		i, err := v.Int64()
		if err != nil {
			f, ferr := v.Float64()
			if ferr != nil {
				return 0, false
			}
			return int(f), true
		}
		return int(i), true
	default:
		return 0, false
	}
}

// marshalCompactJSON 生成不转义非 ASCII 与 HTML 的紧凑 JSON（对齐
// json.dumps(..., ensure_ascii=False)）。
func marshalCompactJSON(value any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// FormatACPError 将 ACP JSON-RPC 错误格式化为清晰说明；针对标准 -32000
// 认证错误补充登录指引。authMethods 可传 []any / []map[string]any / nil。
func FormatACPError(errorData map[string]any, authMethods any) string {
	code, _ := anyToInt(errorData["code"])
	if code != ACPAuthRequiredCode {
		return "ACP: " + marshalCompactJSON(errorData)
	}
	message := strings.TrimSpace(anyToString(errorData["message"]))
	if message == "" {
		message = "需要身份认证"
	}
	hints := []string{}
	if data, ok := errorData["data"].(map[string]any); ok {
		for _, key := range []string{"hint", "details", "description"} {
			if val, ok := data[key].(string); ok && strings.TrimSpace(val) != "" {
				hints = append(hints, strings.TrimSpace(val))
			}
		}
	}
	methods, _ := asAnySlice(authMethods)
	labels := make([]string, 0, len(methods))
	for _, rawMethod := range methods {
		method, ok := rawMethod.(map[string]any)
		if !ok {
			continue
		}
		name := strings.TrimSpace(anyToString(method["name"]))
		if name == "" {
			name = strings.TrimSpace(anyToString(method["id"]))
		}
		varNames := []string{}
		if varsList, ok := asAnySlice(method["vars"]); ok {
			for _, rawVar := range varsList {
				varItem, ok := rawVar.(map[string]any)
				if !ok {
					continue
				}
				varName, ok := varItem["name"].(string)
				if !ok || strings.TrimSpace(varName) == "" {
					continue
				}
				varNames = append(varNames, strings.TrimSpace(varName))
			}
		}
		switch {
		case name != "" && len(varNames) > 0:
			labels = append(labels, fmt.Sprintf("%s（环境变量：%s）", name, strings.Join(varNames, ", ")))
		case name != "":
			labels = append(labels, name)
		case len(varNames) > 0:
			labels = append(labels, fmt.Sprintf("环境变量 %s", strings.Join(varNames, ", ")))
		}
	}
	detail := message
	if len(hints) > 0 {
		detail += "（" + strings.Join(hints, "；") + "）"
	}
	var guidance string
	if len(labels) > 0 {
		guidance = fmt.Sprintf("请在外部 Agent CLI 中先完成登录，或检查认证配置（支持方式：%s）。", strings.Join(labels, " / "))
	} else {
		guidance = "请先在外部 Agent CLI 中完成登录或配置 API Key 后重试。"
	}
	return fmt.Sprintf("外部 Agent 需要身份认证（ACP -32000）：%s。%s", detail, guidance)
}
