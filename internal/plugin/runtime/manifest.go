package runtime

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// 与 Python 版 manifest_validator.py 顶层常量一致的正则与集合。
var (
	pluginIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_]+(?:[.-][A-Za-z0-9_]+)+$`)
	packageNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	httpURLPattern     = regexp.MustCompile(`^https?://.+$`)
	iconNamePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	hexColorPattern    = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
)

// localIconSuffixes 是 local 图标允许的扩展名。
var localIconSuffixes = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".svg": true, ".webp": true}

// reservedPluginDirectoryNames 是保留的插件目录名（casefold 形式）。
var reservedPluginDirectoryNames = map[string]bool{"data": true, "__pycache__": true}

// SupportedManifestVersions 是受支持的 Manifest 协议版本。
var SupportedManifestVersions = []int{2}

// MinPluginManifestVersion 是市场条目可接受的最低 manifest 版本。
//
// 注意：这是**市场目录**的宽松下限（与 Python 参考实现
// `src/plugin_market/catalog.py` 的 `< MIN_PLUGIN_MANIFEST_VERSION` 一致）——
// 市场列出未来的版本，是为了让使用者知道「有更新版本可用」。
// 但**能否真正加载**由 SupportedManifestVersions 决定（见 IsSupportedManifestVersion）。
const MinPluginManifestVersion = 2

// IsSupportedManifestVersion 判断给定的 manifest 协议版本是否**受支持**（可被加载）。
//
// 与 Python 参考实现 `src/plugin_runtime/runner/manifest_validator.py` 的
// `manifest_version not in self.SUPPORTED_MANIFEST_VERSIONS` 语义一致。
//
// 凡是「这个插件到底能不能用」的判断，都应该用这个函数，
// 而不是拿最低版本下限去比 —— 后者会把「未来版本」误判成「可用」。
func IsSupportedManifestVersion(version int) bool {
	for _, v := range SupportedManifestVersions {
		if version == v {
			return true
		}
	}
	return false
}

// supportedManifestVersionsText 把受支持版本列表格式化成 "2" / "2, 3"。
func supportedManifestVersionsText() string {
	parts := make([]string, 0, len(SupportedManifestVersions))
	for _, v := range SupportedManifestVersions {
		parts = append(parts, strconv.Itoa(v))
	}
	return strings.Join(parts, ", ")
}

// IsReservedPluginDirectory 判断 plugins/ 子目录是否为保留目录：
// data、__pycache__（不区分大小写）及 “.“ 开头的隐藏目录。
func IsReservedPluginDirectory(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	return reservedPluginDirectoryNames[name] || strings.HasPrefix(name, ".")
}

// ManifestAuthor 是插件作者信息。
type ManifestAuthor struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// ManifestURLs 是插件相关链接集合。
type ManifestURLs struct {
	Repository    string `json:"repository"`
	Homepage      string `json:"homepage,omitempty"`
	Documentation string `json:"documentation,omitempty"`
	Issues        string `json:"issues,omitempty"`
}

// ManifestVersionRange 是版本闭区间声明。
type ManifestVersionRange struct {
	MinVersion string `json:"min_version"`
	MaxVersion string `json:"max_version"`
}

// ManifestI18n 是国际化配置。
type ManifestI18n struct {
	DefaultLocale    string   `json:"default_locale"`
	LocalesPath      string   `json:"locales_path,omitempty"`
	SupportedLocales []string `json:"supported_locales,omitempty"`
}

// PluginDependencyDefinition 是插件级依赖声明（type=plugin）。
type PluginDependencyDefinition struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	VersionSpec string `json:"version_spec"`
}

// PythonPackageDependencyDefinition 是 Python 包依赖声明（Go 版仅保留描述能力，
// 不做运行环境检查）。对应 type=python_package。
type PythonPackageDependencyDefinition struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	VersionSpec string `json:"version_spec"`
}

// DependencyDefinition 是任意依赖声明的原始视图。
type DependencyDefinition struct {
	Type        string `json:"type"`
	ID          string `json:"id,omitempty"`
	Name        string `json:"name,omitempty"`
	VersionSpec string `json:"version_spec"`
}

// LLMProviderManifestDeclaration 是 Manifest 静态声明的 LLM Provider。
type LLMProviderManifestDeclaration struct {
	ClientType  string `json:"client_type"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Version     string `json:"version,omitempty"`
}

// ManifestDisplayIcon 是插件展示图标声明。
type ManifestDisplayIcon struct {
	Type       string `json:"type"`
	Value      string `json:"value"`
	Fallback   string `json:"fallback,omitempty"`
	Background string `json:"background,omitempty"`
}

// ManifestDisplay 是插件展示元信息。
type ManifestDisplay struct {
	Icon *ManifestDisplayIcon `json:"icon,omitempty"`
}

// PluginManifest 是 Manifest v2 强类型模型。
// 对应 Python 版 PluginManifest（extra=forbid 的部分以显式字段 + Validate 表达）。
type PluginManifest struct {
	ManifestVersion int                              `json:"manifest_version"`
	Version         string                           `json:"version"`
	Name            string                           `json:"name"`
	Description     string                           `json:"description"`
	Author          ManifestAuthor                   `json:"author"`
	License         string                           `json:"license"`
	URLs            ManifestURLs                     `json:"urls"`
	HostApplication ManifestVersionRange             `json:"host_application"`
	SDK             ManifestVersionRange             `json:"sdk"`
	Dependencies    []DependencyDefinition           `json:"dependencies,omitempty"`
	LLMProviders    []LLMProviderManifestDeclaration `json:"llm_providers,omitempty"`
	Capabilities    []string                         `json:"capabilities"`
	I18n            ManifestI18n                     `json:"i18n"`
	ID              string                           `json:"id"`
	PluginType      string                           `json:"plugin_type,omitempty"`
	Display         *ManifestDisplay                 `json:"display,omitempty"`
	Changelog       string                           `json:"changelog,omitempty"`

	// Components 是 Go 版扩展字段：随 manifest 声明的静态组件清单（可选）。
	Components []map[string]any `json:"components,omitempty"`
}

// PluginDependencies 返回插件级依赖列表。
func (m *PluginManifest) PluginDependencies() []DependencyDefinition {
	out := []DependencyDefinition{}
	for _, d := range m.Dependencies {
		if d.Type == "plugin" {
			out = append(out, d)
		}
	}
	return out
}

// PluginDependencyIDs 返回插件级依赖的插件 ID 列表。
func (m *PluginManifest) PluginDependencyIDs() []string {
	ids := []string{}
	for _, d := range m.PluginDependencies() {
		ids = append(ids, d.ID)
	}
	return ids
}

// ParseManifest 解析并校验 manifest 字典。
// 返回 (manifest, errors, warnings)；解析失败时 manifest 为 nil 且 errors 非空。
// forceCompat 为 true 时跳过 Host / SDK 版本范围校验（强制插件兼容模式）。
func ParseManifest(raw map[string]any, hostVersion, sdkVersion string, forceCompat bool) (*PluginManifest, []string, []string) {
	var errs, warns []string
	addErr := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	manifestVersion := toInt(raw["manifest_version"])
	if !IsSupportedManifestVersion(manifestVersion) {
		addErr("Manifest 版本不兼容: manifest_version=%v，仅支持 %s", raw["manifest_version"], supportedManifestVersionsText())
		return nil, errs, warns
	}

	data, err := json.Marshal(raw)
	if err != nil {
		addErr("manifest 序列化失败: %v", err)
		return nil, errs, warns
	}
	var m PluginManifest
	if err := json.Unmarshal(data, &m); err != nil {
		addErr("manifest 结构不合法: %v", err)
		return nil, errs, warns
	}

	// —— 必填字符串字段（对应 _validate_required_string）——
	m.Name = strings.TrimSpace(m.Name)
	m.Description = strings.TrimSpace(m.Description)
	m.License = strings.TrimSpace(m.License)
	m.ID = strings.TrimSpace(m.ID)
	m.Version = strings.TrimSpace(m.Version)
	if m.Name == "" {
		addErr("name 不能为空")
	}
	if m.Description == "" {
		addErr("description 不能为空")
	}
	if m.License == "" {
		addErr("license 不能为空")
	}
	if m.ID == "" {
		addErr("id 不能为空")
	} else if !pluginIDPattern.MatchString(m.ID) {
		addErr("id 必须使用字母/数字/下划线，并以点号或横线分隔，例如 github.author.plugin")
	}
	if !IsValidSemver(m.Version) {
		addErr("version 必须为严格三段式版本号，例如 1.0.0")
	}

	// —— 作者 ——
	if m.Author.Name == "" {
		addErr("author.name 不能为空")
	}
	if m.Author.URL == "" || !httpURLPattern.MatchString(m.Author.URL) {
		addErr("author.url 必须为 http:// 或 https:// 开头的 URL")
	}

	// —— 链接 ——
	if m.URLs.Repository == "" || !httpURLPattern.MatchString(m.URLs.Repository) {
		addErr("urls.repository 必须为 http:// 或 https:// 开头的 URL")
	}
	for _, u := range []struct{ key, val string }{{"homepage", m.URLs.Homepage}, {"documentation", m.URLs.Documentation}, {"issues", m.URLs.Issues}} {
		if u.val != "" && !httpURLPattern.MatchString(u.val) {
			addErr("urls.%s 必须为 http:// 或 https:// 开头的 URL", u.key)
		}
	}

	// —— 版本区间 ——
	for _, r := range []struct {
		name string
		rng  ManifestVersionRange
	}{
		{"host_application", m.HostApplication},
		{"sdk", m.SDK},
	} {
		if !IsValidSemver(r.rng.MinVersion) || !IsValidSemver(r.rng.MaxVersion) {
			addErr("%s 的 min_version/max_version 必须为严格三段式版本号，例如 1.0.0", r.name)
		} else if CompareVersions(r.rng.MinVersion, r.rng.MaxVersion) > 0 {
			addErr("%s 的 min_version 不能大于 max_version", r.name)
		}
	}

	// —— i18n ——
	m.I18n.DefaultLocale = strings.TrimSpace(m.I18n.DefaultLocale)
	if m.I18n.DefaultLocale == "" {
		addErr("i18n.default_locale 不能为空")
	}
	seenLocales := map[string]bool{}
	normalizedLocales := []string{}
	for _, locale := range m.I18n.SupportedLocales {
		l := strings.TrimSpace(locale)
		if l == "" {
			addErr("i18n.supported_locales 中存在空值")
			continue
		}
		if !seenLocales[l] {
			seenLocales[l] = true
			normalizedLocales = append(normalizedLocales, l)
		}
	}
	m.I18n.SupportedLocales = normalizedLocales
	if len(normalizedLocales) > 0 && !seenLocales[m.I18n.DefaultLocale] {
		addErr("default_locale 必须包含在 supported_locales 中")
	}

	// —— capabilities 去重 ——
	seenCaps := map[string]bool{}
	normalizedCaps := []string{}
	for _, c := range m.Capabilities {
		cs := strings.TrimSpace(c)
		if cs == "" {
			addErr("capabilities 中存在空能力名")
			continue
		}
		if !seenCaps[cs] {
			seenCaps[cs] = true
			normalizedCaps = append(normalizedCaps, cs)
		}
	}
	m.Capabilities = normalizedCaps

	// —— 依赖 ——
	pluginDepIDs := map[string]bool{}
	pythonDeps := map[string]bool{}
	for _, d := range m.Dependencies {
		switch d.Type {
		case "plugin":
			if d.ID == m.ID {
				addErr("dependencies 中的插件依赖不能依赖自身")
			}
			if pluginDepIDs[d.ID] {
				addErr("存在重复的插件依赖声明: %s", d.ID)
			}
			pluginDepIDs[d.ID] = true
			if !pluginIDPattern.MatchString(d.ID) {
				addErr("依赖插件 ID 必须使用字母/数字/下划线，并以点号或横线分隔: %s", d.ID)
			}
		case "python_package":
			if !packageNamePattern.MatchString(d.Name) {
				addErr("Python 包名只能包含字母、数字、点号、下划线和横线: %s", d.Name)
			}
			key := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(d.Name, "-", "_"), ".", "_"))
			if pythonDeps[key] {
				addErr("存在重复的 Python 包依赖声明: %s", d.Name)
			}
			pythonDeps[key] = true
		default:
			addErr("依赖类型必须是 plugin 或 python_package: %s", d.Type)
		}
	}

	// —— LLM Provider 去重 ——
	providerTypes := map[string]bool{}
	for _, p := range m.LLMProviders {
		p.ClientType = strings.TrimSpace(p.ClientType)
		if p.ClientType == "" {
			addErr("llm_providers.client_type 不能为空")
			continue
		}
		if providerTypes[p.ClientType] {
			addErr("存在重复的 LLM Provider 声明: %s", p.ClientType)
		}
		providerTypes[p.ClientType] = true
	}

	// —— 展示图标 ——
	if m.Display != nil && m.Display.Icon != nil {
		icon := m.Display.Icon
		if strings.TrimSpace(icon.Value) == "" {
			addErr("图标值不能为空")
		}
		switch icon.Type {
		case "lucide":
			if !iconNamePattern.MatchString(icon.Value) {
				addErr("lucide 图标名只能包含字母、数字、下划线和横线")
			}
		case "local":
			if filepath.IsAbs(icon.Value) || strings.Contains(icon.Value, "..") ||
				strings.Contains(icon.Value, "\x00") || strings.HasPrefix(icon.Value, "/") || strings.HasPrefix(icon.Value, "\\") {
				addErr("local 图标路径必须是插件目录内的相对路径")
			}
			ext := strings.ToLower(filepath.Ext(icon.Value))
			if !localIconSuffixes[ext] {
				addErr("local 图标仅支持 jpg、jpeg、png、svg、webp")
			}
		case "emoji":
			// emoji 值仅要求非空。
		default:
			addErr("图标类型必须是 lucide/emoji/local: %s", icon.Type)
		}
		if icon.Background != "" && !hexColorPattern.MatchString(icon.Background) {
			addErr("background 必须为 #RRGGBB 格式")
		}
		if icon.Fallback != "" && !iconNamePattern.MatchString(icon.Fallback) {
			addErr("fallback 只能包含字母、数字、下划线和横线")
		}
	}

	// —— changelog ——
	if m.Changelog != "" {
		normalized := strings.TrimSpace(m.Changelog)
		if normalized == "" {
			addErr("changelog 不能为空字符串")
		} else if !httpURLPattern.MatchString(normalized) {
			if filepath.IsAbs(normalized) || strings.Contains(normalized, "..") ||
				strings.Contains(normalized, "\x00") || strings.HasPrefix(normalized, "/") || strings.HasPrefix(normalized, "\\") {
				addErr("changelog 必须为插件目录内的相对路径或 http(s) URL")
			} else if !strings.EqualFold(filepath.Ext(normalized), ".md") {
				addErr("插件内更新日志路径必须指向 Markdown 文件")
			}
			m.Changelog = normalized
		}
	}

	if m.PluginType == "" {
		m.PluginType = "extension"
	}

	if len(errs) > 0 {
		return nil, errs, warns
	}

	// —— 运行时兼容性校验（Host / SDK 版本范围）——
	if forceCompat {
		warns = append(warns,
			fmt.Sprintf("已开启强制插件兼容，跳过版本校验（插件声明 Host %s - %s、SDK %s - %s，当前 Host %s / SDK %s）",
				m.HostApplication.MinVersion, m.HostApplication.MaxVersion,
				m.SDK.MinVersion, m.SDK.MaxVersion, hostVersion, sdkVersion))
	} else {
		hostOK, hostMsg := VersionInRange(hostVersion, m.HostApplication.MinVersion, m.HostApplication.MaxVersion)
		if !hostOK {
			if IsSameMajorMinorHigherVersion(hostVersion, m.HostApplication.MaxVersion) {
				warns = append(warns, fmt.Sprintf("当前版本 %s 以兼容模式加载插件（插件声明的 Host 最高支持版本为 %s）",
					hostVersion, NormalizeVersion(m.HostApplication.MaxVersion)))
			} else {
				errs = append(errs, fmt.Sprintf("Host 版本不兼容: %s (当前 Host: %s)", hostMsg, hostVersion))
			}
		}
		// SDK 版本超出范围仅警告放行，与 Python 版一致。
		sdkOK, sdkMsg := VersionInRange(sdkVersion, m.SDK.MinVersion, m.SDK.MaxVersion)
		if !sdkOK {
			warns = append(warns, fmt.Sprintf("SDK 版本超出插件声明范围，已放行: %s (当前 SDK: %s)", sdkMsg, sdkVersion))
		}
	}
	if len(errs) > 0 {
		return nil, errs, warns
	}
	return &m, errs, warns
}

// LoadManifestFromPath 从插件目录读取并解析 _manifest.json。
// requireEntrypoint 表示是否要求目录内存在入口文件（Go 版为 main.go 标记文件
// 不存在时回退到 plugin.py，保持与 Python 插件目录布局的兼容）。
// disabled 为 true 时跳过运行时兼容性校验（对应 is_plugin_disabled 的 skip 语义）。
func LoadManifestFromPath(pluginPath, hostVersion, sdkVersion string, forceCompat, requireEntrypoint, disabled bool) (*PluginManifest, []string, []string) {
	var warns []string
	manifestPath := filepath.Join(pluginPath, "_manifest.json")
	if _, err := os.Stat(manifestPath); err != nil {
		return nil, []string{"缺少 _manifest.json"}, warns
	}
	if requireEntrypoint {
		hasEntry := false
		for _, entry := range []string{"plugin.py", "main.go", "plugin.json"} {
			if _, err := os.Stat(filepath.Join(pluginPath, entry)); err == nil {
				hasEntry = true
				break
			}
		}
		if !hasEntry {
			return nil, []string{"缺少 plugin.py"}, warns
		}
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, []string{fmt.Sprintf("manifest 读取失败: %v", err)}, warns
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, []string{fmt.Sprintf("manifest 解析失败: %v", err)}, warns
	}
	if data == nil {
		return nil, []string{"manifest 顶层必须为 JSON 对象"}, warns
	}
	return ParseManifest(data, hostVersion, sdkVersion, forceCompat || disabled)
}

// IteratePluginManifests 扫描插件根目录，返回所有可成功解析的 (目录, manifest)。
// enabledOnly 为 true 时跳过 config.toml 中明确禁用的插件。
func IteratePluginManifests(pluginDirs []string, requireEntrypoint, enabledOnly, forceCompat bool, hostVersion, sdkVersion string) []DiscoveredPlugin {
	out := []DiscoveredPlugin{}
	for _, root := range pluginDirs {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		var candidates []string
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			full := filepath.Join(root, e.Name())
			if IsReservedPluginDirectory(full) {
				continue
			}
			candidates = append(candidates, full)
		}
		sortStrings(candidates)
		for _, candidate := range candidates {
			if enabledOnly && IsPluginDisabled(candidate) {
				continue
			}
			m, errs, warns := LoadManifestFromPath(candidate, hostVersion, sdkVersion, forceCompat, requireEntrypoint, false)
			if m == nil {
				if len(errs) > 0 {
					// 预扫描场景不输出错误，由加载边界统一记录。
					_ = errs
				}
				continue
			}
			out = append(out, DiscoveredPlugin{Path: candidate, Manifest: m, Warnings: warns})
		}
	}
	return out
}

// DiscoveredPlugin 是目录扫描发现的一个插件。
type DiscoveredPlugin struct {
	Path     string
	Manifest *PluginManifest
	Warnings []string
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}
