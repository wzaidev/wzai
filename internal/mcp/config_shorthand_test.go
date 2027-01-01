package mcp

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

func TestBuildServerRuntimeConfigStdioShorthand(t *testing.T) {
	cfg := BuildServerRuntimeConfig(config.MCPServerItemConfig{
		Name:      "git",
		Transport: "stdio",
		URL:       `stdio://["uvx","mcp-server-git","--repository","/tmp/repo"]`,
	})
	assert.Equal(t, TransportStdio, cfg.Transport)
	assert.Equal(t, TransportStdio, cfg.TransportType())
	assert.Equal(t, "uvx", cfg.Command)
	assert.Equal(t, []string{"mcp-server-git", "--repository", "/tmp/repo"}, cfg.Args)
	assert.Empty(t, cfg.URL)
}

func TestBuildServerRuntimeConfigSSEShorthandAndBasicAuth(t *testing.T) {
	cfg := BuildServerRuntimeConfig(config.MCPServerItemConfig{
		Name: "legacy-sse",
		URL:  "sse://alice:s3cr3t@example.com:8443/mcp?token=abc",
	})
	assert.Equal(t, TransportSSE, cfg.Transport)
	assert.Equal(t, TransportSSE, cfg.TransportType())
	assert.Equal(t, "http://example.com:8443/mcp?token=abc", cfg.URL)
	assert.NotContains(t, cfg.URL, "alice")
	headers := cfg.BuildHTTPHeaders()
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cr3t"))
	assert.Equal(t, want, headers["Authorization"])
}

func TestBuildServerRuntimeConfigExtraProtocolShorthand(t *testing.T) {
	streamable := BuildServerRuntimeConfig(config.MCPServerItemConfig{
		Name: "streamable",
		URL:  "streamable+https://bob:pw@mcp.example.com/v1",
	})
	assert.Equal(t, TransportStreamableHTTP, streamable.Transport)
	assert.Equal(t, "https://mcp.example.com/v1", streamable.URL)
	assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("bob:pw")), streamable.Headers["Authorization"])

	sse := BuildServerRuntimeConfig(config.MCPServerItemConfig{
		Name: "sse-https",
		URL:  "sse+https://host.example.com/sse",
	})
	assert.Equal(t, TransportSSE, sse.Transport)
	assert.Equal(t, "https://host.example.com/sse", sse.URL)
}

func TestBuildServerRuntimeConfigInfersHTTPTransport(t *testing.T) {
	sse := BuildServerRuntimeConfig(config.MCPServerItemConfig{Name: "a", URL: "https://example.com/sse/"})
	assert.Equal(t, TransportSSE, sse.Transport)

	streamable := BuildServerRuntimeConfig(config.MCPServerItemConfig{Name: "b", URL: "https://example.com/mcp"})
	assert.Equal(t, TransportStreamableHTTP, streamable.Transport)

	explicit := BuildServerRuntimeConfig(config.MCPServerItemConfig{
		Name: "c", Transport: TransportStreamableHTTP, URL: "https://example.com/sse",
	})
	assert.Equal(t, TransportStreamableHTTP, explicit.Transport, "显式 transport 不应被路径推断覆盖")
}

func TestBuildServerRuntimeConfigAuthPrecedence(t *testing.T) {
	explicitHeader := BuildServerRuntimeConfig(config.MCPServerItemConfig{
		Name:    "explicit",
		URL:     "sse://alice:s3cr3t@example.com/mcp",
		Headers: map[string]string{"Authorization": "Token custom"},
	})
	assert.Equal(t, "Token custom", explicitHeader.BuildHTTPHeaders()["Authorization"])
	assert.Equal(t, "http://example.com/mcp", explicitHeader.URL)

	bearer := BuildServerRuntimeConfig(config.MCPServerItemConfig{
		Name: "bearer",
		URL:  "streamable+https://alice:s3cr3t@example.com/mcp",
		Authorization: config.MCPAuthorizationConfig{
			Mode:        "bearer",
			BearerToken: "tok-123",
		},
	})
	assert.Equal(t, "Bearer tok-123", bearer.BuildHTTPHeaders()["Authorization"])
	assert.Equal(t, "https://example.com/mcp", bearer.URL)
}

func TestBuildServerRuntimeConfigInvalidStdioShorthandFallsBack(t *testing.T) {
	raw := `stdio://["uvx","broken`
	cfg := BuildServerRuntimeConfig(config.MCPServerItemConfig{
		Name:      "bad",
		Transport: "stdio",
		URL:       raw,
	})
	assert.Equal(t, "stdio", cfg.Transport)
	assert.Equal(t, raw, cfg.URL, "非法简写应保留原值，由连接阶段报错")
	assert.Equal(t, "unknown", cfg.TransportType())

	empty := BuildServerRuntimeConfig(config.MCPServerItemConfig{Name: "empty", URL: "stdio://"})
	assert.Equal(t, "stdio://", empty.URL)
	require.NotEqual(t, TransportStdio, empty.TransportType())
}

func TestBuildServerRuntimeConfigPlainURLUserinfoStripped(t *testing.T) {
	cfg := BuildServerRuntimeConfig(config.MCPServerItemConfig{
		Name:      "plain",
		Transport: TransportSSE,
		URL:       "https://user:p%40ss@mcp.example.com/events",
	})
	assert.Equal(t, TransportSSE, cfg.Transport)
	assert.Equal(t, "https://mcp.example.com/events", cfg.URL)
	assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("user:p@ss")), cfg.Headers["Authorization"])
}
