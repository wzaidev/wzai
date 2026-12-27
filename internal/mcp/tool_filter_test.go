package mcp

// MCP 工具 include/exclude 过滤的测试。
//
// 关注点三条：
//  1. exclude 命中的工具**不出现在** ToolSpecs() 里（模型看不到，也调不到）；
//  2. include 是白名单：只有命中的工具放行；
//  3. **不配过滤时全部放行**（回归红线：加过滤功能不能改变既有行为）。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// TestMCPToolFilterExcludesMatchingTools 验证过滤只影响命中的工具。
func TestMCPToolFilterExcludesMatchingTools(t *testing.T) {
	cases := []struct {
		name    string
		filter  ToolFilterRuntimeConfig
		tools   []string
		wantIn  []string
		wantOut []string
	}{
		{
			name:   "不配过滤时全部放行",
			tools:  []string{"search", "write_file"},
			wantIn: []string{"search", "write_file"},
		},
		{
			name:    "exclude 精确名",
			filter:  ToolFilterRuntimeConfig{Exclude: []string{"write_file"}},
			tools:   []string{"search", "write_file"},
			wantIn:  []string{"search"},
			wantOut: []string{"write_file"},
		},
		{
			name:    "exclude 通配模式",
			filter:  ToolFilterRuntimeConfig{Exclude: []string{"search_*"}},
			tools:   []string{"search_web", "search_files", "write_file"},
			wantIn:  []string{"write_file"},
			wantOut: []string{"search_web", "search_files"},
		},
		{
			name:    "include 白名单",
			filter:  ToolFilterRuntimeConfig{Include: []string{"search*"}},
			tools:   []string{"search_web", "write_file"},
			wantIn:  []string{"search_web"},
			wantOut: []string{"write_file"},
		},
		{
			name:    "白名单与黑名单同时命中时黑名单排除",
			filter:  ToolFilterRuntimeConfig{Include: []string{"search*"}, Exclude: []string{"search_files"}},
			tools:   []string{"search_web", "search_files", "write_file"},
			wantIn:  []string{"search_web"},
			wantOut: []string{"search_files", "write_file"},
		},
		{
			name:    "空过滤项不生效",
			filter:  ToolFilterRuntimeConfig{Include: []string{""}, Exclude: []string{""}},
			tools:   []string{"search"},
			wantIn:  []string{"search"},
			wantOut: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tools := make([]Tool, 0, len(tc.tools))
			for _, name := range tc.tools {
				tools = append(tools, Tool{Name: name})
			}

			manager := NewManager(BuildClientRuntimeConfig(config.MCPConfig{}), nil, true)
			conn := newFakeConnection(t, "server-a", tools, nil, nil)
			// 过滤配置随连接走（连接持有自己的运行时配置）。
			conn.config.ToolFilter = tc.filter

			manager.mu.Lock()
			manager.connections["server-a"] = conn
			manager.registerToolsLocked("server-a", conn)
			manager.mu.Unlock()

			// 模型侧看到的工具清单。
			names := map[string]bool{}
			for _, spec := range manager.ToolSpecs() {
				names[spec.Name] = true
			}
			for _, want := range tc.wantIn {
				assert.True(t, names[want], "工具 %s 应当保留", want)
			}
			for _, notWant := range tc.wantOut {
				assert.False(t, names[notWant], "工具 %s 应当被过滤掉", notWant)
				// 被过滤的工具也**调不到**（没有注册可达名）。
				_, ok := manager.ServerForTool(notWant)
				assert.False(t, ok, "被过滤的工具不应有可达名")
			}

			// 状态快照与运维页面展示的是过滤后的可用清单，计数必须来自同一集合；
			// 不能直接统计服务器过滤前的 conn.Tools()，否则数量与清单互相矛盾。
			status := manager.GetStatusSnapshot()
			require.Len(t, status.Servers, 1)
			server := status.Servers[0]
			assert.Len(t, server.Tools, len(tc.wantIn), "服务器工具清单只应含过滤后条目")
			assert.Equal(t, len(tc.wantIn), server.ToolCount, "服务器计数必须与工具清单一致")
			assert.Equal(t, len(tc.wantIn), status.ToolCount, "全局计数必须只统计过滤后工具")
			assert.Equal(t, len(tc.wantIn), manager.ToolCount(), "ToolCount 查询也必须遵守过滤口径")
		})
	}
}

// TestMCPToolFilterConfigReachesRuntime 验证 toml 里的过滤配置能传到运行时。
func TestMCPToolFilterConfigReachesRuntime(t *testing.T) {
	server := config.MCPServerItemConfig{
		Name: "server-a",
		ToolFilter: config.MCPToolFilterConfig{
			Include: []string{"search*"},
			Exclude: []string{"search_files"},
		},
	}

	runtimeCfg := BuildServerRuntimeConfig(server)
	require.Equal(t, []string{"search*"}, runtimeCfg.ToolFilter.Include, "白名单应传到运行时")
	require.Equal(t, []string{"search_files"}, runtimeCfg.ToolFilter.Exclude, "黑名单应传到运行时")

	// 传过去的配置真的生效。
	assert.True(t, MatchToolFilter("search_web", runtimeCfg.ToolFilter), "命中白名单的工具应放行")
	assert.False(t, MatchToolFilter("search_files", runtimeCfg.ToolFilter), "黑名单命中的工具应排除")
	assert.False(t, MatchToolFilter("write_file", runtimeCfg.ToolFilter), "不在白名单的工具应排除")

	// 没配过滤时全部放行（默认行为不变）。
	empty := BuildServerRuntimeConfig(config.MCPServerItemConfig{Name: "server-b"})
	assert.True(t, MatchToolFilter("anything", empty.ToolFilter), "没配过滤时应全部放行")
}
