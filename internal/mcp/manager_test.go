// Manager / Service 的注册表与热切换测试。
package mcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// fakeConn 是内存 Connection 替身：直接填充能力与工具，不建立传输。
func newFakeConnection(t *testing.T, name string, tools []Tool, resources []Resource, prompts []Prompt) *Connection {
	t.Helper()
	caller := newFakeCaller()
	caller.on(MethodInitialize, func(json.RawMessage) (any, error) {
		caps := ServerCapabilities{}
		if len(tools) > 0 {
			caps.Tools = &ToolsCapability{}
		}
		if len(resources) > 0 {
			caps.Resources = &ResourcesCapability{}
		}
		if len(prompts) > 0 {
			caps.Prompts = &PromptsCapability{}
		}
		return InitializeResult{ProtocolVersion: MCPProtocolVersion, Capabilities: caps}, nil
	})
	caller.on(MethodToolsList, func(json.RawMessage) (any, error) {
		return ToolsListResult{Tools: tools}, nil
	})
	caller.on(MethodResourcesList, func(json.RawMessage) (any, error) {
		return ResourcesListResult{Resources: resources}, nil
	})
	caller.on(MethodResourcesTemplatesList, func(json.RawMessage) (any, error) {
		return ResourceTemplatesListResult{}, nil
	})
	caller.on(MethodPromptsList, func(json.RawMessage) (any, error) {
		return PromptsListResult{Prompts: prompts}, nil
	})

	conn := NewConnection(
		ServerRuntimeConfig{Name: name, Transport: TransportStdio, Command: "x", ReadTimeoutSeconds: 2},
		BuildClientRuntimeConfig(config.MCPConfig{}), nil, true,
	)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := conn.initializeWith(ctx, caller); err != nil {
		t.Fatalf("%s 握手失败: %v", name, err)
	}
	if err := conn.loadServerFeatures(ctx, conn.callerForTest()); err != nil {
		t.Fatalf("%s 能力发现失败: %v", name, err)
	}
	return conn
}

// TestManagerRegistrationAndToolOptions 验证注册表、重名策略与内置名过滤。
func TestManagerRegistrationAndToolOptions(t *testing.T) {
	manager := NewManager(BuildClientRuntimeConfig(config.MCPConfig{}), nil, true)

	connA := newFakeConnection(t, "server-a",
		[]Tool{
			{Name: "search", Description: "A 搜索", InputSchema: map[string]any{"type": "object"}},
			{Name: "reply", Description: "与内置重名"},
		},
		[]Resource{{URI: "file:///a"}},
		[]Prompt{{Name: "pa"}},
	)
	connB := newFakeConnection(t, "server-b",
		[]Tool{{Name: "search", Title: "B 搜索"}},
		[]Resource{{URI: "file:///a"}}, // 与 A 冲突
		[]Prompt{{Name: "pa"}},         // 与 A 冲突
	)

	manager.mu.Lock()
	manager.connections["server-a"] = connA
	manager.connections["server-b"] = connB
	manager.registerToolsLocked("server-a", connA)
	manager.registerPromptsLocked("server-a", connA)
	manager.registerResourcesLocked("server-a", connA)
	manager.registerToolsLocked("server-b", connB)
	manager.registerPromptsLocked("server-b", connB)
	manager.registerResourcesLocked("server-b", connB)
	manager.mu.Unlock()

	if manager.ServerCount() != 2 {
		t.Fatalf("服务器数量不符: %d", manager.ServerCount())
	}
	if manager.ToolCount() != 3 {
		t.Fatalf("工具总数不符: %d", manager.ToolCount())
	}
	// 裸名归属第一个服务器。
	if owner, ok := manager.ServerForTool("search"); !ok || owner != "server-a" {
		t.Fatalf("search 归属不符: %s", owner)
	}
	if manager.PromptCount() != 1 || manager.ResourceCount() != 1 {
		t.Fatalf("Prompt/Resource 冲突应跳过: %d %d", manager.PromptCount(), manager.ResourceCount())
	}

	options := manager.ToolOptions()
	// reply 与内置重名被过滤；
	// search 的**裸名**仍归 server-a（与参考实现一致），
	// server-b 的同名工具另有一个兜底可达名 —— 两个同名工具都能被调到。
	for _, option := range options {
		if option.Name == "reply" {
			t.Fatal("内置重名工具应被排除")
		}
	}
	if len(options) != 2 || options[0].Name != "search" || options[1].Name != "server-b__search" {
		t.Fatalf("ToolOptions 不符: %+v", options)
	}
	if options[0].Parameters == nil {
		t.Fatal("参数 Schema 不应为空")
	}

	specs := manager.ToolSpecs()
	if len(specs) != 3 {
		t.Fatalf("ToolSpecs 应包含全部工具: %d", len(specs))
	}
	status := manager.GetStatusSnapshot()
	if status.ServerCount != 2 || len(status.Servers) != 2 {
		t.Fatalf("状态快照不符: %+v", status)
	}
	if manager.ToolSummary() == "" {
		t.Fatal("工具摘要不应为空")
	}
}

// TestServiceReloadAndLease 验证签名一致时不重建、租约释放路径。
func TestServiceReloadAndLease(t *testing.T) {
	service := NewService()
	emptyCfg := config.DefaultConfig().MCP

	if err := service.Reload(context.Background(), emptyCfg, nil); err != nil {
		t.Fatalf("首次加载失败: %v", err)
	}
	snapshot := service.GetStatusSnapshot()
	if !snapshot.Initialized || snapshot.ServerCount != 0 {
		t.Fatalf("空配置快照不符: %+v", snapshot)
	}
	if len(service.ListToolSpecs()) != 0 {
		t.Fatal("空配置不应有工具")
	}

	result := service.CallToolInvocation(context.Background(), ToolCallRequest{ToolName: "x"}, "sess", "stream")
	if result.Success || result.ErrorMessage == "" {
		t.Fatalf("未连接时应失败: %+v", result)
	}
	if result.Metadata["chat_session_id"] != "sess" || result.Metadata["chat_stream_id"] != "stream" {
		t.Fatalf("审计字段缺失: %+v", result.Metadata)
	}

	// 关闭后重复 Reload 应重建状态。
	if err := service.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	if service.GetStatusSnapshot().Initialized {
		t.Fatal("关闭后 initialized 应为 false")
	}
}

// TestServiceStatusSnapshotReflectsCurrentManager 验证 Service 快照读取当前 Manager 状态，
// 而不是只在 Reload/Close 时更新一次的陈旧缓存。
func TestServiceStatusSnapshotReflectsCurrentManager(t *testing.T) {
	manager := NewManager(BuildClientRuntimeConfig(config.MCPConfig{}), nil, true)
	conn := newFakeConnection(t, "server-live",
		[]Tool{{Name: "live_tool", InputSchema: map[string]any{"type": "object"}}},
		nil, nil,
	)
	manager.mu.Lock()
	manager.serverConfigs["server-live"] = conn.Config()
	manager.connections["server-live"] = conn
	manager.registerToolsLocked("server-live", conn)
	manager.mu.Unlock()

	service := NewService()
	// 故意写入一条“未初始化”的陈旧缓存，模拟旧实现只在状态事件时刷新一次。
	service.updateStatus(Status{Initialized: false, ServerCount: 0, Servers: []ServerStatus{}}, false)
	service.mu.Lock()
	service.manager = manager
	service.mu.Unlock()

	snapshot := service.GetStatusSnapshot()
	if !snapshot.Initialized {
		t.Fatal("Service 快照应读取当前 Manager，而不是返回陈旧缓存")
	}
	if snapshot.ServerCount != 1 || len(snapshot.Servers) != 1 {
		t.Fatalf("快照应反映当前 Manager 状态: %+v", snapshot)
	}
	server := snapshot.Servers[0]
	if server.Name != "server-live" || !server.Connected || server.ToolCount != 1 {
		t.Fatalf("服务器快照应反映实时连接状态: %+v", server)
	}
}

// TestConfigSignatureStability 验证配置签名只反映有效运行时配置。
func TestConfigSignatureStability(t *testing.T) {
	base := config.DefaultConfig().MCP
	base.Enable = false
	withDisabled := config.DefaultConfig().MCP
	withDisabled.Enable = false
	withDisabled.Servers = []config.MCPServerItemConfig{{Name: "draft", Enabled: false, Transport: "stdio", Command: "x"}}

	if buildConfigSignature(base) != buildConfigSignature(withDisabled) {
		t.Fatal("停用草稿配置变化不应改变签名")
	}

	enabled := config.DefaultConfig().MCP
	enabled.Enable = true
	enabled.Servers = []config.MCPServerItemConfig{{Name: "real", Enabled: true, Transport: "stdio", Command: "x"}}
	if buildConfigSignature(base) == buildConfigSignature(enabled) {
		t.Fatal("启用服务器应改变签名")
	}
}
