// Manifest v2 解析与校验的单元测试。
//
// 对应 Python 版 plugin_runtime/runner/manifest_validator.py 的行为验证。
package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// validManifestRaw 返回一份满足 Manifest v2 全部必填字段的原始字典。
func validManifestRaw() map[string]any {
	return map[string]any{
		"manifest_version": 2,
		"id":               "github.example.demo",
		"name":             "演示插件",
		"version":          "1.2.3",
		"description":      "用于测试的插件",
		"license":          "MIT",
		"author": map[string]any{
			"name": "示例作者",
			"url":  "https://example.com/author",
		},
		"urls": map[string]any{
			"repository": "https://github.com/example/demo",
		},
		"host_application": map[string]any{"min_version": "1.0.0", "max_version": "2.0.0"},
		"sdk":              map[string]any{"min_version": "1.0.0", "max_version": "2.0.0"},
		"i18n": map[string]any{
			"default_locale":    "zh-CN",
			"supported_locales": []any{"zh-CN", "en-US", "zh-CN"},
		},
		"capabilities": []any{"tool", " hook ", "tool"},
	}
}

// TestParseManifestValid 验证合法 manifest 能通过校验并完成规范化。
func TestParseManifestValid(t *testing.T) {
	manifest, errs, warns := ParseManifest(validManifestRaw(), "1.5.0", "1.4.0", false)
	require.Empty(t, errs)
	require.Empty(t, warns)
	require.NotNil(t, manifest)
	require.Equal(t, "github.example.demo", manifest.ID)
	require.Equal(t, "1.2.3", manifest.Version)
	require.Equal(t, "extension", manifest.PluginType)                // 默认插件类型
	require.Equal(t, []string{"tool", "hook"}, manifest.Capabilities) // 去重并去空白
	require.Equal(t, []string{"zh-CN", "en-US"}, manifest.I18n.SupportedLocales)

	// 插件级依赖筛选。
	manifest.Dependencies = []DependencyDefinition{
		{Type: "plugin", ID: "github.example.dep"},
		{Type: "python_package", Name: "requests"},
	}
	require.Len(t, manifest.PluginDependencies(), 1)
	require.Equal(t, []string{"github.example.dep"}, manifest.PluginDependencyIDs())
}

// TestParseManifestRejectsMissingFields 验证缺少必填字段与 manifest 版本不兼容。
func TestParseManifestRejectsMissingFields(t *testing.T) {
	raw := validManifestRaw()
	delete(raw, "name")
	manifest, errs, _ := ParseManifest(raw, "1.5.0", "1.4.0", false)
	require.Nil(t, manifest)
	require.Contains(t, strings.Join(errs, ";"), "name 不能为空")

	// manifest_version 必须为 2。
	raw = validManifestRaw()
	raw["manifest_version"] = 1
	manifest, errs, _ = ParseManifest(raw, "1.5.0", "1.4.0", false)
	require.Nil(t, manifest)
	require.Contains(t, strings.Join(errs, ";"), "Manifest 版本不兼容")

	// id 必须带分隔符（如 github.author.plugin）。
	raw = validManifestRaw()
	raw["id"] = "nodot"
	_, errs, _ = ParseManifest(raw, "1.5.0", "1.4.0", false)
	require.Contains(t, strings.Join(errs, ";"), "id 必须使用字母/数字/下划线")

	// version 必须是严格三段式。
	raw = validManifestRaw()
	raw["version"] = "1.0"
	_, errs, _ = ParseManifest(raw, "1.5.0", "1.4.0", false)
	require.Contains(t, strings.Join(errs, ";"), "version 必须为严格三段式版本号")
}

// TestParseManifestRejectsBadVersionRanges 验证版本区间声明不合法的情况。
func TestParseManifestRejectsBadVersionRanges(t *testing.T) {
	// SDK 版本号不是三段式。
	raw := validManifestRaw()
	raw["sdk"] = map[string]any{"min_version": "1.0", "max_version": "2.0.0"}
	_, errs, _ := ParseManifest(raw, "1.5.0", "1.4.0", false)
	require.Contains(t, strings.Join(errs, ";"), "sdk 的 min_version/max_version 必须为严格三段式版本号")

	// min_version 大于 max_version。
	raw = validManifestRaw()
	raw["host_application"] = map[string]any{"min_version": "2.0.0", "max_version": "1.0.0"}
	_, errs, _ = ParseManifest(raw, "1.5.0", "1.4.0", false)
	require.Contains(t, strings.Join(errs, ";"), "host_application 的 min_version 不能大于 max_version")
}

// TestParseManifestHostCompatibility 验证 Host / SDK 版本范围的运行时兼容策略：
// Host 超出范围直接失败（同主次版本补丁号更高时降级为告警），SDK 超出范围仅告警，
// 强制兼容模式跳过全部版本校验。
func TestParseManifestHostCompatibility(t *testing.T) {
	// Host 超出声明上限且不是同主次版本 → 硬失败。
	raw := validManifestRaw()
	raw["host_application"] = map[string]any{"min_version": "1.0.0", "max_version": "1.0.0"}
	manifest, errs, _ := ParseManifest(raw, "1.5.0", "1.4.0", false)
	require.Nil(t, manifest)
	require.Contains(t, strings.Join(errs, ";"), "Host 版本不兼容")

	// 仅补丁号更高 → 兼容模式告警放行。
	raw = validManifestRaw()
	raw["host_application"] = map[string]any{"min_version": "1.0.0", "max_version": "1.2.3"}
	manifest, errs, warns := ParseManifest(raw, "1.2.4", "1.4.0", false)
	require.Empty(t, errs)
	require.NotNil(t, manifest)
	require.Contains(t, strings.Join(warns, ";"), "兼容模式加载插件")

	// SDK 超出范围仅告警，不阻断加载。
	raw = validManifestRaw()
	raw["sdk"] = map[string]any{"min_version": "1.0.0", "max_version": "1.0.0"}
	manifest, errs, warns = ParseManifest(raw, "1.5.0", "2.0.0", false)
	require.Empty(t, errs)
	require.NotNil(t, manifest)
	require.Contains(t, strings.Join(warns, ";"), "SDK 版本超出插件声明范围")

	// 强制兼容模式跳过版本校验，只产生一条告警。
	raw = validManifestRaw()
	raw["host_application"] = map[string]any{"min_version": "9.0.0", "max_version": "10.0.0"}
	manifest, errs, warns = ParseManifest(raw, "1.0.0", "1.0.0", true)
	require.Empty(t, errs)
	require.NotNil(t, manifest)
	require.Contains(t, strings.Join(warns, ";"), "强制插件兼容")
}

// TestLoadManifestFromPath 验证从插件目录读取 _manifest.json 及入口文件检查。
func TestLoadManifestFromPath(t *testing.T) {
	dir := t.TempDir()
	data, err := json.Marshal(validManifestRaw())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "_manifest.json"), data, 0o644))

	// 要求入口文件但目录内没有。
	_, errs, _ := LoadManifestFromPath(dir, "1.5.0", "1.4.0", false, true, false)
	require.Contains(t, errs, "缺少 plugin.py")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "plugin.py"), []byte("# 占位入口"), 0o644))
	manifest, errs, warns := LoadManifestFromPath(dir, "1.5.0", "1.4.0", false, true, false)
	require.Empty(t, errs)
	require.Empty(t, warns)
	require.NotNil(t, manifest)
	require.Equal(t, "github.example.demo", manifest.ID)

	// 目录内没有 _manifest.json。
	_, errs, _ = LoadManifestFromPath(t.TempDir(), "1.5.0", "1.4.0", false, false, false)
	require.Contains(t, errs, "缺少 _manifest.json")

	// disabled=true 时按强制兼容处理，Host 版本不再阻断加载。
	raw := validManifestRaw()
	raw["host_application"] = map[string]any{"min_version": "9.0.0", "max_version": "10.0.0"}
	data, err = json.Marshal(raw)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "_manifest.json"), data, 0o644))
	manifest, errs, warns = LoadManifestFromPath(dir, "1.0.0", "1.0.0", false, false, true)
	require.Empty(t, errs)
	require.NotNil(t, manifest)
	require.NotEmpty(t, warns)
}

// TestIsReservedPluginDirectory 验证 plugins/ 下的保留目录判定。
func TestIsReservedPluginDirectory(t *testing.T) {
	require.True(t, IsReservedPluginDirectory("plugins/data"))
	require.True(t, IsReservedPluginDirectory("plugins/__pycache__"))
	require.True(t, IsReservedPluginDirectory("plugins/.hidden"))
	require.False(t, IsReservedPluginDirectory("plugins/my_plugin"))
}

// TestIsPluginDisabled 验证 config.toml 的 plugin.enabled 开关解析。
func TestIsPluginDisabled(t *testing.T) {
	dir := t.TempDir()
	require.False(t, IsPluginDisabled(dir)) // 无 config.toml 默认启用

	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[plugin]\nenabled = false\n"), 0o644))
	require.True(t, IsPluginDisabled(dir))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[plugin]\nenabled = true\n"), 0o644))
	require.False(t, IsPluginDisabled(dir))

	// 配置解析失败不视为禁用。
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("invalid = ["), 0o644))
	require.False(t, IsPluginDisabled(dir))
}
