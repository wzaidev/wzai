package plugin

// internal/plugin 顶层包目前没有自己的 Go 源文件（manifest 解析与组件注册中心
// 都在 internal/plugin/runtime 子包里），这个文件是顶层目录上的**跨包钉子**：
// 通过 runtime 包的**导出 API** 把两条最容易悄悄变松的不变式钉住，
// 将来任何人放宽了 runtime 侧的行为，这里会第一时间报出来。
//
// 两条不变式：
//
//  1. manifest_version 缺失 / 不是数字 / 低于最低版本时，manifest 必须被**拒绝**，
//     错误信息要点名出问题的取值，绝不能“按默认值放行”。
//  2. 组件注册遇到空名字或重名时行为必须确定（空名拒绝、重名后注册覆盖先注册），
//     并且批量注册失败时注册中心**保持原状**，不留下半注册状态。
//
// 说明：runtime 子包本身不在本次改动范围内，这里只读它的导出 API，不改它一行。

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/plugin/runtime"
)

// edgeBaseManifest 返回一份除 manifest_version 外都合法的 manifest。
func edgeBaseManifest() map[string]any {
	return map[string]any{
		"version":     "1.0.0",
		"name":        "边界用例插件",
		"description": "用于 manifest 边界测试的插件",
		"author": map[string]any{
			"name": "Tester",
			"url":  "https://example.com/tester",
		},
		"license": "MIT",
		"urls": map[string]any{
			"repository": "https://github.com/tester/demo",
		},
		"host_application": map[string]any{
			"min_version": "0.0.1",
			"max_version": "99.99.99",
		},
		"sdk": map[string]any{
			"min_version": "0.0.1",
			"max_version": "99.99.99",
		},
		"capabilities": []string{"command"},
		"i18n": map[string]any{
			"default_locale": "zh-CN",
		},
		"id": "tester.demo",
	}
}

// TestManifestRejectsMalformedVersions 验证非法 manifest_version 一律被拒绝且点名取值。
func TestManifestRejectsMalformedVersions(t *testing.T) {
	cases := []struct {
		name    string
		omit    bool
		value   any
		wantMsg string
	}{
		{name: "缺失 manifest_version", omit: true, wantMsg: "manifest_version=<nil>"},
		{name: "不是数字", value: "abc", wantMsg: "manifest_version=abc"},
		{name: "数字字符串同样不接受", value: "2", wantMsg: "manifest_version=2"},
		{name: "布尔值", value: true, wantMsg: "manifest_version=true"},
		{name: "低于最低版本", value: 1, wantMsg: "manifest_version=1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := edgeBaseManifest()
			if tc.omit {
				delete(raw, "manifest_version")
			} else {
				raw["manifest_version"] = tc.value
			}

			manifest, errs, _ := runtime.ParseManifest(raw, "1.0.0", "1.0.0", false)
			require.Nil(t, manifest, "非法 manifest_version 必须被拒绝，不能按默认值放行")
			require.NotEmpty(t, errs, "拒绝时必须给出错误说明")

			joined := strings.Join(errs, "；")
			assert.Contains(t, joined, tc.wantMsg, "错误信息必须点名出问题的取值")
			assert.Contains(t, joined, "仅支持 2", "错误信息必须说明支持的版本")
		})
	}

	// 对照组：合法版本号照常通过（否则上面的断言会退化成空断言）。
	raw := edgeBaseManifest()
	raw["manifest_version"] = runtime.MinPluginManifestVersion
	manifest, errs, _ := runtime.ParseManifest(raw, "1.0.0", "1.0.0", false)
	require.NotNil(t, manifest, "合法 manifest 必须被接受")
	assert.Empty(t, errs)
	assert.Equal(t, "tester.demo", manifest.ID)
}

// TestComponentRegistryRejectsDuplicateOrInvalidComponents 验证组件注册的空名/重名语义。
func TestComponentRegistryRejectsDuplicateOrInvalidComponents(t *testing.T) {
	registry := runtime.NewComponentRegistry()

	// 空组件名：必须被拒绝，且注册中心保持为空。
	err := registry.RegisterComponent("   ", "TOOL", "p.plugin", nil, "", nil)
	require.Error(t, err, "空组件名必须被拒绝")
	var regErr *runtime.ComponentRegistrationError
	require.ErrorAs(t, err, &regErr)
	assert.Contains(t, regErr.Error(), "组件名称不能为空")
	assert.Equal(t, 0, registry.GetStats()["total"], "被拒绝的组件不得留下任何登记")
	_, found := registry.GetComponent("p.plugin.")
	assert.False(t, found, "被拒绝的组件不得出现在注册中心里")

	// 同名组件：后注册覆盖先注册（确定性语义），且不重复累计。
	require.NoError(t, registry.RegisterComponent("search", "TOOL", "p.plugin",
		map[string]any{"description": "旧描述"}, "", nil))
	require.NoError(t, registry.RegisterComponent("search", "TOOL", "p.plugin",
		map[string]any{"description": "新描述"}, "", nil))

	entry, found := registry.GetComponent("p.plugin.search")
	require.True(t, found)
	assert.Equal(t, "新描述", entry.Description, "同名组件应当是后注册覆盖先注册")
	assert.Equal(t, 1, registry.GetStats()["total"], "同名组件不得重复累计")
	assert.Equal(t, 1, registry.GetStats()["tool"], "类型索引也不得重复累计")

	// 批量注册里有非法组件：整体失败，注册中心保持原状（不能半注册）。
	before := registry.GetStats()["total"]
	_, err = registry.RegisterPluginComponents("p.plugin", []map[string]any{
		{"name": "ok", "component_type": "COMMAND"},
		{"name": "", "component_type": "TOOL"},
	})
	require.Error(t, err, "批量注册里有非法组件时必须整体失败")
	assert.Equal(t, before, registry.GetStats()["total"], "批量注册失败不得留下半注册状态")
	entry, found = registry.GetComponent("p.plugin.search")
	require.True(t, found, "批量注册失败不得动到已有组件")
	assert.Equal(t, "新描述", entry.Description)

	// 批量注册成功：整组替换（旧的同名组件被移除）。
	count, err := registry.RegisterPluginComponents("p.plugin", []map[string]any{
		{"name": "only", "component_type": "COMMAND"},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	assert.Equal(t, 1, registry.GetStats()["total"])
	_, found = registry.GetComponent("p.plugin.search")
	assert.False(t, found, "批量替换后旧组件应当被移除")
}
