package mcp

// 同名 MCP 工具的可达性测试。
//
// 关注点三条：
//  1. 两台服务器暴露同名工具时，**两个都能被调到**（而不是只有一个静默不可达）；
//     裸名仍然归先注册的那个（既有行为不变）。
//  2. 兜底可达名不会被别的工具裸名占掉（必要时继续派生）。
//  3. 兜底名有长度上限，且**确定性**：同样输入两次结果一致、不同输入结果不同。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// sameNameServer 是测试场景里的一台假服务器。
type sameNameServer struct {
	name  string
	tools []Tool
	// marker 是这台服务器 tools/call 时返回的标记，用来区分调用到了谁。
	marker string
}

// attachSameNameToolCall 给假服务器装上 tools/call 处理器，返回可区分的结果。
func attachSameNameToolCall(t *testing.T, conn *Connection, marker string) {
	t.Helper()
	caller, ok := conn.callerForTest().(*fakeCaller)
	require.True(t, ok)
	caller.on(MethodToolsCall, func(json.RawMessage) (any, error) {
		return ToolsCallResult{Content: []ContentBlock{{Type: "text", Text: marker}}}, nil
	})
}

// TestSameNamedToolsFromDifferentServersAreBothReachable 验证同名工具两个都能调到。
func TestSameNamedToolsFromDifferentServersAreBothReachable(t *testing.T) {
	cases := []struct {
		name string
		// servers 按注册顺序排列。
		servers []sameNameServer
		// bareOwner 是裸名应当归属的服务器（先注册的那个）。
		bareOwner string
		// aliasServer 是拿到兜底可达名的服务器。
		aliasServer string
		// wantAlias 是期望的兜底可达名。
		wantAlias string
	}{
		{
			name: "两台服务器同名工具",
			servers: []sameNameServer{
				{name: "server-a", tools: []Tool{{Name: "search", Description: "A 搜索"}}, marker: "来自 server-a"},
				{name: "server-b", tools: []Tool{{Name: "search", Description: "B 搜索"}}, marker: "来自 server-b"},
			},
			bareOwner:   "server-a",
			aliasServer: "server-b",
			wantAlias:   "server-b__search",
		},
		{
			name: "兜底名撞上另一台服务器的工具裸名",
			servers: []sameNameServer{
				// 先占住 "server-b__search" 这个裸名（正好是 server-b 的兜底名候选）。
				{name: "server-a", tools: []Tool{{Name: "server-b__search"}}, marker: "来自 server-a"},
				// 再让 server-c 占用 "search" 的裸名。
				{name: "server-c", tools: []Tool{{Name: "search"}}, marker: "来自 server-c"},
				// server-b 的 "search" 只能走兜底名，而候选名已被占用 → 继续派生。
				{name: "server-b", tools: []Tool{{Name: "search"}}, marker: "来自 server-b"},
			},
			bareOwner:   "server-c",
			aliasServer: "server-b",
			wantAlias:   "server-b__search_2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(BuildClientRuntimeConfig(config.MCPConfig{}), nil, true)
			manager.mu.Lock()
			for _, srv := range tc.servers {
				conn := newFakeConnection(t, srv.name, srv.tools, nil, nil)
				attachSameNameToolCall(t, conn, srv.marker)
				manager.connections[srv.name] = conn
				manager.registerToolsLocked(srv.name, conn)
			}
			manager.mu.Unlock()

			// 裸名仍然归先注册的那个服务器（既有行为不变）。
			owner, ok := manager.ServerForTool("search")
			require.True(t, ok, "裸名必须仍然是已注册工具")
			assert.Equal(t, tc.bareOwner, owner, "裸名必须归先注册的服务器")

			// 冲突方拿到兜底可达名，且指向自己。
			aliasOwner, ok := manager.ServerForTool(tc.wantAlias)
			require.True(t, ok, "兜底可达名必须已注册")
			assert.Equal(t, tc.aliasServer, aliasOwner, "兜底可达名必须指向冲突的那台服务器")

			// 两个都能被真正调到（路由 → 原始工具名 → 服务器）。
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			bareResult := manager.CallToolRequest(ctx, ToolCallRequest{ToolName: "search"})
			require.True(t, bareResult.Success, "裸名调用必须成功: %s", bareResult.ErrorMessage)
			assert.Contains(t, bareResult.Content, tc.bareOwner, "裸名必须调到先注册的那台服务器")

			aliasResult := manager.CallToolRequest(ctx, ToolCallRequest{ToolName: tc.wantAlias})
			require.True(t, aliasResult.Success, "兜底名调用必须成功: %s", aliasResult.ErrorMessage)
			assert.Contains(t, aliasResult.Content, tc.aliasServer, "兜底名必须调到冲突的那台服务器")

			// 模型侧能看到两个工具（否则等于换个名字继续静默不可达）。
			names := map[string]bool{}
			for _, option := range manager.ToolOptions() {
				names[option.Name] = true
			}
			assert.True(t, names["search"], "裸名工具必须出现在工具清单里")
			assert.True(t, names[tc.wantAlias], "兜底可达名必须出现在工具清单里")
		})
	}
}

// TestPrefixedToolNameIsBoundedAndDeterministic 验证长度封顶与确定性。
func TestPrefixedToolNameIsBoundedAndDeterministic(t *testing.T) {
	cases := []struct {
		name      string
		server    string
		tool      string
		wantClamp bool
	}{
		{name: "普通长度", server: "server-a", tool: "search", wantClamp: false},
		{name: "超长服务器名", server: strings.Repeat("s", 40), tool: strings.Repeat("t", 40), wantClamp: true},
		{name: "超长工具名", server: "server", tool: strings.Repeat("t", 80), wantClamp: true},
		{name: "名字含非法字符", server: "my-server.v2", tool: "search all", wantClamp: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildPrefixedToolName(tc.server, tc.tool)

			// 长度上限：provider 侧函数名超过 64 字符会让整个请求被 400。
			assert.LessOrEqual(t, len(got), MaxToolNameLength, "兜底名必须不超过长度上限")
			assert.Regexp(t, `^[A-Za-z0-9_-]+$`, got, "兜底名只允许字母数字、下划线与连字符")

			// 确定性：同样输入两次必须完全一致（重连后名字不变，prompt 缓存不破）。
			assert.Equal(t, got, BuildPrefixedToolName(tc.server, tc.tool), "同样输入必须得到同样结果")

			// 不同输入必须得到不同结果。
			other := BuildPrefixedToolName(tc.server, tc.tool+"x")
			assert.NotEqual(t, got, other, "不同输入必须得到不同结果")

			if tc.wantClamp {
				assert.Equal(t, MaxToolNameLength, len(got), "超长名字必须被截到上限")
				// 截断后带一个确定性的哈希后缀（sha256 前 8 位）。
				suffix := got[len(got)-ToolNameHashLength:]
				assert.Regexp(t, `^[0-9a-f]{8}$`, suffix, "截断后必须带哈希后缀")
				assert.Contains(t, got, "__", "截断后仍应保留服务器与工具的分隔")
			}
		})
	}
}
