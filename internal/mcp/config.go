// Package mcp 实现 MCP（Model Context Protocol）客户端。
//
// 对应 Python 版 src/mcp_module/*：
//   - config.py          运行时配置转换
//   - models.py          工具/Prompt/Resource 结构化模型
//   - connection.py      单服务器连接生命周期
//   - manager.py         多服务器连接管理
//   - service.py         进程级共享服务（热切换）
//   - provider.py        工具 Provider（对接统一工具注册表 / llm.ToolOption）
//   - hooks.py           宿主回调声明
//   - host_llm_bridge.py Sampling 请求到宿主大模型的桥接
//   - stdio_filter.py    容错版 stdio 传输（丢弃违规 stdout 噪声）
package mcp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// AuthMode 是 MCP HTTP 认证模式。
type AuthMode string

// 认证模式常量。
const (
	AuthModeNone   AuthMode = "none"
	AuthModeBearer AuthMode = "bearer"
)

// 传输类型常量。
const (
	TransportStdio          = "stdio"
	TransportStreamableHTTP = "streamable_http"
	TransportSSE            = "sse"
)

// 默认超时，与 Python 版保持一致。
const (
	defaultHTTPTimeoutSeconds = 30.0
	defaultReadTimeoutSeconds = 300.0
)

// AuthorizationRuntimeConfig 是 MCP HTTP 认证运行时配置。
//
// 对应 Python 版 MCPAuthorizationRuntimeConfig。
type AuthorizationRuntimeConfig struct {
	Mode        AuthMode `json:"mode"`
	BearerToken string   `json:"bearer_token"`
}

// RootRuntimeConfig 是 MCP Root 运行时配置。
//
// 对应 Python 版 MCPRootRuntimeConfig。
type RootRuntimeConfig struct {
	URI  string `json:"uri"`
	Name string `json:"name"`
}

// ClientRuntimeConfig 是 MCP 客户端宿主能力运行时配置。
//
// 对应 Python 版 MCPClientRuntimeConfig。
type ClientRuntimeConfig struct {
	ClientName           string              `json:"client_name"`
	ClientVersion        string              `json:"client_version"`
	EnableRoots          bool                `json:"enable_roots"`
	Roots                []RootRuntimeConfig `json:"roots"`
	EnableSampling       bool                `json:"enable_sampling"`
	SamplingTaskName     string              `json:"sampling_task_name"`
	SamplingToolSupport  bool                `json:"sampling_tool_support"`
	EnableElicitation    bool                `json:"enable_elicitation"`
	ElicitationAllowForm bool                `json:"elicitation_allow_form"`
	ElicitationAllowURL  bool                `json:"elicitation_allow_url"`
}

// ToolFilterRuntimeConfig 是工具过滤的运行时配置。
//
// Include 是白名单、Exclude 是黑名单；都没配 = 全部放行。
type ToolFilterRuntimeConfig struct {
	Include []string `json:"include"`
	Exclude []string `json:"exclude"`
}

// ServerRuntimeConfig 是单个 MCP 服务器的运行时配置。
//
// 对应 Python 版 MCPServerRuntimeConfig。
type ServerRuntimeConfig struct {
	Name               string                     `json:"name"`
	Transport          string                     `json:"transport"`
	Command            string                     `json:"command"`
	Args               []string                   `json:"args"`
	Env                map[string]string          `json:"env"`
	URL                string                     `json:"url"`
	Headers            map[string]string          `json:"headers"`
	HTTPTimeoutSeconds float64                    `json:"http_timeout_seconds"`
	ReadTimeoutSeconds float64                    `json:"read_timeout_seconds"`
	Authorization      AuthorizationRuntimeConfig `json:"authorization"`
	ToolFilter         ToolFilterRuntimeConfig    `json:"tool_filter"`
}

// TransportType 返回实际生效的传输类型。
//
// 对应 Python 版 MCPServerRuntimeConfig.transport_type。
func (c ServerRuntimeConfig) TransportType() string {
	switch c.Transport {
	case TransportStdio:
		if c.Command != "" {
			return TransportStdio
		}
	case TransportStreamableHTTP:
		if c.URL != "" {
			return TransportStreamableHTTP
		}
	case TransportSSE:
		if c.URL != "" {
			return TransportSSE
		}
	}
	return "unknown"
}

// HTTPTimeout 返回连接超时（带默认值）。
func (c ServerRuntimeConfig) HTTPTimeout() time.Duration {
	seconds := c.HTTPTimeoutSeconds
	if seconds <= 0 {
		seconds = defaultHTTPTimeoutSeconds
	}
	return time.Duration(seconds * float64(time.Second))
}

// ReadTimeout 返回读取超时（带默认值）。
func (c ServerRuntimeConfig) ReadTimeout() time.Duration {
	seconds := c.ReadTimeoutSeconds
	if seconds <= 0 {
		seconds = defaultReadTimeoutSeconds
	}
	return time.Duration(seconds * float64(time.Second))
}

// BuildHTTPHeaders 构建远程 HTTP 连接需要附加的请求头。
//
// 对应 Python 版 build_http_headers。
func (c ServerRuntimeConfig) BuildHTTPHeaders() map[string]string {
	headers := make(map[string]string, len(c.Headers)+1)
	for k, v := range c.Headers {
		headers[k] = v
	}
	if c.Authorization.Mode == AuthModeBearer {
		token := trimSpace(c.Authorization.BearerToken)
		if token != "" {
			headers["Authorization"] = "Bearer " + token
		}
	}
	return headers
}

// BuildClientRuntimeConfig 将官方 MCP 客户端配置转换为运行时结构。
//
// 对应 Python 版 build_mcp_client_runtime_config。
func BuildClientRuntimeConfig(cfg config.MCPConfig) ClientRuntimeConfig {
	roots := make([]RootRuntimeConfig, 0, len(cfg.Client.Roots.Items))
	for _, item := range cfg.Client.Roots.Items {
		if !item.Enabled {
			continue
		}
		uri := trimSpace(item.URI)
		if uri == "" {
			continue
		}
		roots = append(roots, RootRuntimeConfig{URI: uri, Name: trimSpace(item.Name)})
	}

	clientName := trimSpace(cfg.Client.ClientName)
	if clientName == "" {
		clientName = "wzai"
	}
	clientVersion := trimSpace(cfg.Client.ClientVersion)
	if clientVersion == "" {
		clientVersion = "1.0.0"
	}
	samplingTask := trimSpace(cfg.Client.Sampling.TaskName)
	if samplingTask == "" {
		samplingTask = "utils"
	}

	return ClientRuntimeConfig{
		ClientName:           clientName,
		ClientVersion:        clientVersion,
		EnableRoots:          cfg.Client.Roots.Enable && len(roots) > 0,
		Roots:                roots,
		EnableSampling:       cfg.Client.Sampling.Enable,
		SamplingTaskName:     samplingTask,
		SamplingToolSupport:  cfg.Client.Sampling.ToolSupport,
		EnableElicitation:    cfg.Client.Elicitation.Enable,
		ElicitationAllowForm: cfg.Client.Elicitation.AllowForm,
		ElicitationAllowURL:  cfg.Client.Elicitation.AllowURL,
	}
}

// BuildServerRuntimeConfig 将单个官方 MCP 服务配置转换为运行时配置。
//
// 对应 Python 版 build_mcp_server_runtime_config。
//
// 支持 URL 简写（对齐 AmritaCore resolve_transport）：
//   - stdio://["cmd","arg1",...]：解析为 stdio 命令与参数；
//   - sse://host/path：等价于 sse+http://host/path；
//   - streamable://host/path：等价于 streamable+http://host/path；
//   - sse+https://... / streamable+https://...：显式指定协议。
//
// 普通 http(s) 或简写 URL 中的 user:pass@ 会从 URL 中剥离，并转换为
// Authorization: Basic ... 请求头（显式 Authorization 头或 bearer 配置优先）。
func BuildServerRuntimeConfig(server config.MCPServerItemConfig) ServerRuntimeConfig {
	transport := trimSpace(server.Transport)
	command := trimSpace(server.Command)
	urlValue := trimSpace(server.URL)
	args := make([]string, len(server.Args))
	copy(args, server.Args)
	env := make(map[string]string, len(server.Env))
	for k, v := range server.Env {
		env[k] = v
	}
	headers := make(map[string]string, len(server.Headers)+1)
	for k, v := range server.Headers {
		headers[k] = v
	}
	mode := AuthMode(trimSpace(server.Authorization.Mode))
	if mode != AuthModeBearer {
		mode = AuthModeNone
	}

	if urlValue != "" {
		parsed, err := parseMCPURLInput(urlValue)
		if err != nil {
			log.Warnf("MCP 服务器 '%s' URL 简写解析失败，将按原值使用: %v", trimSpace(server.Name), err)
		} else {
			if parsed.Matched {
				transport = parsed.Transport
				if parsed.Transport == TransportStdio {
					command = parsed.Command
					args = parsed.Args
					urlValue = ""
				} else {
					urlValue = parsed.URL
				}
			} else {
				urlValue = parsed.URL
			}
			if parsed.HasUserInfo {
				applyBasicAuthHeader(headers, parsed.Username, parsed.Password, mode)
			}
		}
	}

	// transport 留空 / auto 且提供了 http(s) URL 时按路径推断：
	// 以 /sse 结尾按 SSE，其余按 streamable HTTP（与 AmritaCore auto 一致）。
	if transport == "" || strings.EqualFold(transport, "auto") {
		if inferred := inferHTTPTransport(urlValue); inferred != "" {
			transport = inferred
		}
	}

	return ServerRuntimeConfig{
		Name:               trimSpace(server.Name),
		Transport:          transport,
		Command:            command,
		Args:               args,
		Env:                env,
		URL:                urlValue,
		Headers:            headers,
		HTTPTimeoutSeconds: server.HTTPTimeoutSeconds,
		ReadTimeoutSeconds: server.ReadTimeoutSeconds,
		Authorization: AuthorizationRuntimeConfig{
			Mode:        mode,
			BearerToken: trimSpace(server.Authorization.BearerToken),
		},
		ToolFilter: ToolFilterRuntimeConfig{
			Include: append([]string(nil), server.ToolFilter.Include...),
			Exclude: append([]string(nil), server.ToolFilter.Exclude...),
		},
	}
}

// parsedMCPURL 是一次 MCP URL 简写解析的结果。
type parsedMCPURL struct {
	Matched     bool
	Transport   string
	URL         string
	Command     string
	Args        []string
	Username    string
	Password    string
	HasUserInfo bool
}

// parseMCPURLInput 解析 MCP URL 简写并剥离可能存在的 userinfo。
//
// 对无法识别的 scheme 原样返回；stdio:// 载荷非法时返回错误，由调用方
// 记录告警并回退到原始配置。
func parseMCPURLInput(raw string) (parsedMCPURL, error) {
	s := strings.TrimSpace(raw)
	out := parsedMCPURL{URL: s}
	idx := strings.Index(s, "://")
	if idx <= 0 {
		return out, nil
	}
	scheme := strings.ToLower(s[:idx])
	rest := s[idx+3:]

	switch {
	case scheme == "stdio":
		if strings.TrimSpace(rest) == "" {
			return out, fmt.Errorf(`stdio:// 后必须是 JSON 数组，例如 stdio://["uvx","mcp-server-git"]`)
		}
		var cmdList []string
		if err := json.Unmarshal([]byte(rest), &cmdList); err != nil {
			return out, fmt.Errorf("stdio:// 载荷不是合法 JSON 字符串数组: %w", err)
		}
		if len(cmdList) == 0 || strings.TrimSpace(cmdList[0]) == "" {
			return out, fmt.Errorf("stdio:// 载荷必须是非空 JSON 字符串数组")
		}
		out.Matched = true
		out.Transport = TransportStdio
		out.Command = strings.TrimSpace(cmdList[0])
		out.Args = append([]string(nil), cmdList[1:]...)
		out.URL = ""
		return out, nil
	case scheme == "sse":
		out.Matched = true
		out.Transport = TransportSSE
		out.URL = "http://" + rest
	case scheme == "streamable":
		out.Matched = true
		out.Transport = TransportStreamableHTTP
		out.URL = "http://" + rest
	case strings.Contains(scheme, "+"):
		extra, proto, _ := strings.Cut(scheme, "+")
		if (extra == "sse" || extra == "streamable") && (proto == "http" || proto == "https") {
			out.Matched = true
			if extra == "sse" {
				out.Transport = TransportSSE
			} else {
				out.Transport = TransportStreamableHTTP
			}
			out.URL = proto + "://" + rest
		}
	}

	if strings.HasPrefix(out.URL, "http://") || strings.HasPrefix(out.URL, "https://") {
		u, err := url.Parse(out.URL)
		if err != nil {
			return out, err
		}
		if u.User != nil {
			out.Username = u.User.Username()
			out.Password, _ = u.User.Password()
			out.HasUserInfo = out.Username != "" || out.Password != ""
			u.User = nil
			out.URL = u.String()
		}
	}
	return out, nil
}

// applyBasicAuthHeader 把 URL userinfo 转成 Basic 认证头。
// 显式 Authorization 头优先；bearer 模式由 BuildHTTPHeaders 覆盖。
func applyBasicAuthHeader(headers map[string]string, username, password string, mode AuthMode) {
	if mode == AuthModeBearer || username == "" && password == "" {
		return
	}
	for key := range headers {
		if strings.EqualFold(key, "authorization") {
			return
		}
	}
	headers["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
}

// inferHTTPTransport 在未显式指定传输时按 URL 路径推断 HTTP 传输类型。
func inferHTTPTransport(rawURL string) string {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if strings.HasSuffix(strings.TrimRight(strings.ToLower(u.Path), "/"), "/sse") {
		return TransportSSE
	}
	return TransportStreamableHTTP
}

// BuildServerRuntimeConfigs 将官方 MCP 配置转换为运行时配置列表。
//
// 对应 Python 版 build_mcp_server_runtime_configs。
func BuildServerRuntimeConfigs(cfg config.MCPConfig) []ServerRuntimeConfig {
	if !cfg.Enable {
		return nil
	}
	out := make([]ServerRuntimeConfig, 0, len(cfg.Servers))
	for _, server := range cfg.Servers {
		if !server.Enabled {
			continue
		}
		out = append(out, BuildServerRuntimeConfig(server))
	}
	return out
}

// trimSpace 是 strings.TrimSpace 的本地别名。
func trimSpace(s string) string { return strings.TrimSpace(s) }
