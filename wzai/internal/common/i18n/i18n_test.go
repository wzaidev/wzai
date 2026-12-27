// i18n 包的单元测试：加载 fixture 文案、T() 命中/未命中、语言切换。
package i18n

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeLocaleFile 在临时目录写入 locales/<locale>/<name>.json。
func writeLocaleFile(t *testing.T, root, locale, name, content string) {
	t.Helper()
	dir := filepath.Join(root, locale)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
}

// fixtureRoot 构造两套语言的文案目录。
func fixtureRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeLocaleFile(t, root, "zh-CN", "console.json",
		`{"console.title":"wzai 管理终端","console.help_title":"管理指令","console.bad":{"one":"跳过"}}`)
	writeLocaleFile(t, root, "zh-CN", "core.json", `{"core.not_found":"未找到资源"}`)
	writeLocaleFile(t, root, "en-US", "console.json",
		`{"console.title":"wzai Console","console.file_updated":"{file_name} 配置文件已经更新。"}`)
	return root
}

// resetForTest 复位包级状态（Go 测试共享进程，必须显式清理）。
func resetForTest(t *testing.T, root string) {
	t.Helper()
	Reset()
	t.Cleanup(Reset)
	SetRoot(root)
}

// TestNormalizeLocale 验证语言标签规范化（对应 Python loaders.normalize_locale）。
func TestNormalizeLocale(t *testing.T) {
	cases := map[string]string{
		"zh_CN":      "zh-CN",
		"  en_us  ":  "en-US",
		"ZH-cN":      "zh-CN",
		"zh_Hans_CN": "zh-Hans-CN",
		"":           "",
		"ko":         "ko",
	}
	for input, want := range cases {
		require.Equal(t, want, normalizeLocale(input), input)
	}
}

// TestTHitAndMiss 验证命中返回译文、未命中返回 fallback。
func TestTHitAndMiss(t *testing.T) {
	resetForTest(t, fixtureRoot(t))

	require.Equal(t, "wzai 管理终端", T("console.title", "fallback"))
	require.Equal(t, "未找到资源", T("core.not_found", "fallback"))
	// 未登记的 key 与空 key 都回退到 fallback。
	require.Equal(t, "回退文案", T("console.missing", "回退文案"))
	require.Equal(t, "回退文案", T("", "回退文案"))
	// 非字符串值（复数对象）被跳过，因此也是未命中。
	require.Equal(t, "fb", T("console.bad", "fb"))

	require.True(t, Has("console.title"))
	require.False(t, Has("console.missing"))
}

// TestTfPlaceholders 验证 {name} 占位符替换（对应 Python format_template）。
func TestTfPlaceholders(t *testing.T) {
	resetForTest(t, fixtureRoot(t))

	got := Tf("console.file_updated", "fb", map[string]string{"file_name": "bot_config"})
	require.Equal(t, "fb", got, "zh-CN 未提供该 key 时按 fallback 格式化")

	got = Tf("console.title", "fb", map[string]string{"ignored": "x"})
	require.Equal(t, "wzai 管理终端", got)

	writeLocaleFile(t, LocalesRoot(), "zh-CN", "extra.json",
		`{"config.file_updated":"{file_name} 已更新，Old: {old} -> New: {new}"}`)
	Reload()
	got = Tf("config.file_updated", "fb", map[string]string{
		"file_name": "model_config", "old": "1.0", "new": "1.1",
	})
	require.Equal(t, "model_config 已更新，Old: 1.0 -> New: 1.1", got)
}

// TestLocaleSwitch 验证语言切换与默认语言回退。
func TestLocaleSwitch(t *testing.T) {
	resetForTest(t, fixtureRoot(t))

	require.Equal(t, DefaultLocale, Locale())

	require.NoError(t, SetLocale("en_US"))
	require.Equal(t, "en-US", Locale())
	require.Equal(t, "wzai Console", T("console.title", "fb"))
	// en-US 缺失的 key 回退到默认语言 zh-CN。
	require.Equal(t, "未找到资源", T("core.not_found", "fb"))

	// 不存在的语言在加载时即报错，且当前语言保持不变。
	require.Error(t, SetLocale("de-DE"))
	require.Equal(t, "en-US", Locale())

	require.NoError(t, SetLocale("zh-CN"))
	require.Equal(t, "wzai 管理终端", T("console.title", "fb"))

	require.Error(t, SetLocale("   "))
}

// TestLocaleFromEnv 验证 WZAI_LOCALE 决定初始语言，
// 旧的 MAIBOT_LOCALE 作为弃用别名仍可读。
func TestLocaleFromEnv(t *testing.T) {
	root := fixtureRoot(t)
	Reset()
	t.Cleanup(Reset)
	t.Setenv(LocaleEnv, "en-us")
	SetRoot(root)

	require.Equal(t, "en-US", Locale())
	require.Equal(t, "wzai Console", T("console.title", "fb"))

	// 旧变量名仍然可用（弃用别名）。
	Reset()
	t.Setenv(LocaleEnv, "")
	t.Setenv(legacyLocaleEnv, "en-us")
	SetRoot(root)

	require.Equal(t, "en-US", Locale(), "旧的 MAIBOT_LOCALE 应继续生效")

	// 新旧同时存在时以新名为准。
	Reset()
	t.Setenv(LocaleEnv, "zh-cn")
	SetRoot(root)

	require.Equal(t, "zh-CN", Locale(), "WZAI_LOCALE 应优先于旧变量名")

	Reset()
	t.Setenv(LocaleEnv, "")
	t.Setenv(legacyLocaleEnv, "")
	SetRoot(root)
	require.Equal(t, DefaultLocale, Locale())
}

// TestMissingLocaleDirectory 验证文案目录整体缺失时使用 fallback 而不 panic。
func TestMissingLocaleDirectory(t *testing.T) {
	resetForTest(t, filepath.Join(t.TempDir(), "not-here"))
	require.Equal(t, "fallback", T("console.title", "fallback"))
	require.Equal(t, "fallback", Tf("console.title", "fallback", map[string]string{"a": "b"}))
	require.False(t, Has("console.title"))
}

// TestCatalogCached 验证同一语言的文案只读盘一次（缓存生效）。
func TestCatalogCached(t *testing.T) {
	root := fixtureRoot(t)
	resetForTest(t, root)

	require.Equal(t, "wzai 管理终端", T("console.title", "fb"))
	// 直接改盘但不 Reload：仍返回缓存值。
	writeLocaleFile(t, root, "zh-CN", "console.json", `{"console.title":"改后的标题"}`)
	require.Equal(t, "wzai 管理终端", T("console.title", "fb"))

	Reload()
	require.Equal(t, "改后的标题", T("console.title", "fb"))
}

// TestLocalesRootDefault 验证未覆盖时根目录指向资源目录下的 locales。
func TestLocalesRootDefault(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	require.Equal(t, filepath.Join("locales"), filepath.Base(LocalesRoot()))
}

// TestRepositoryLocales 验证仓库根 locales/ 的真实文案可被加载（文件已拷贝到位）。
func TestRepositoryLocales(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	root := LocalesRoot()
	if _, err := os.Stat(filepath.Join(root, "zh-CN")); err != nil {
		t.Skip("仓库 locales 目录不可用（资源目录不同）")
	}

	require.Equal(t, "配置文件监视器已启动", T("config.file_watcher_started", "fb"))
	require.NoError(t, SetLocale("en-US"))
	require.Equal(t, "Config file watcher started", T("config.file_watcher_started", "fb"))

	require.NoError(t, SetLocale("ja-JP"))
	require.NotEmpty(t, T("config.file_watcher_started", "fb"))

	// 仓库只有四种语言，其余语言在切换时即报错（避免带着无效语言运行）。
	require.Error(t, SetLocale("fr-FR"))
	require.Equal(t, "ja-JP", Locale())
}
