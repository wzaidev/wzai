package runtime

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
)

// pluginIDPathPattern 校验插件 ID 可安全作为单级目录名使用。
var pluginIDPathPattern = regexp.MustCompile(`^[A-Za-z0-9_]+(?:[.-][A-Za-z0-9_]+)+$`)

// PluginPaths 是插件可使用的运行时路径。
// 对应 Python 版 runner/plugin_paths.py 的 PluginPaths。
type PluginPaths struct {
	// DataDir 是持久数据目录（<root>/data/plugins/<plugin_id>）。
	DataDir string
	// RuntimeDir 是非持久运行时目录（<root>/temp/plugins/<plugin_id>）。
	RuntimeDir string
}

// EnsureChildPath 解析路径并确保它没有逃逸出给定根目录。
// 对应 Python 版 ensure_child_path。
func EnsureChildPath(path, root string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errPluginPathEscape{path: absPath}
	}
	return absPath, nil
}

type errPluginPathEscape struct{ path string }

func (e errPluginPathEscape) Error() string { return "插件路径逃逸: " + e.path }

// ValidatePluginIDForPath 校验插件 ID 可安全作为单级目录名使用。
func ValidatePluginIDForPath(pluginID string) (string, error) {
	normalized := strings.TrimSpace(pluginID)
	if !pluginIDPathPattern.MatchString(normalized) {
		return "", &PluginIDError{ID: pluginID, Reason: "非法插件 ID"}
	}
	if strings.Contains(normalized, "/") || strings.Contains(normalized, "\\") {
		return "", &PluginIDError{ID: pluginID, Reason: "插件 ID 不能包含路径分隔符"}
	}
	if normalized == "." || normalized == ".." || strings.Contains(normalized, "..") {
		return "", &PluginIDError{ID: pluginID, Reason: "插件 ID 不能包含路径跳转片段"}
	}
	return normalized, nil
}

// PluginIDError 表示插件 ID 不合法。
type PluginIDError struct{ ID, Reason string }

// Error 实现 error 接口。
func (e *PluginIDError) Error() string { return e.Reason + ": " + e.ID }

// BuildPluginPaths 为插件分配持久数据目录和非持久运行时目录。
func BuildPluginPaths(pluginID, projectRoot string) (*PluginPaths, error) {
	safeID, err := ValidatePluginIDForPath(pluginID)
	if err != nil {
		return nil, err
	}
	dataRoot, err := filepath.Abs(filepath.Join(projectRoot, "data", "plugins"))
	if err != nil {
		return nil, err
	}
	runtimeRoot, err := filepath.Abs(filepath.Join(projectRoot, "temp", "plugins"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataRoot, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(runtimeRoot, 0o755); err != nil {
		return nil, err
	}
	dataDir, err := EnsureChildPath(filepath.Join(dataRoot, safeID), dataRoot)
	if err != nil {
		return nil, err
	}
	runtimeDir, err := EnsureChildPath(filepath.Join(runtimeRoot, safeID), runtimeRoot)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(runtimeDir, 0o755); err != nil {
		return nil, err
	}
	return &PluginPaths{DataDir: dataDir, RuntimeDir: runtimeDir}, nil
}

// pluginEnabledConfig 对应插件 config.toml 中 [plugin] 段。
type pluginEnabledConfig struct {
	Plugin struct {
		Enabled *bool `toml:"enabled"`
	} `toml:"plugin"`
}

// IsPluginDisabled 读取插件目录 config.toml 的 plugin.enabled 开关。
// 只跳过明确禁用的插件；配置错误不视为禁用。
// 对应 Python 版 runner/plugin_enabled.py。
func IsPluginDisabled(pluginDir string) bool {
	data, err := os.ReadFile(filepath.Join(pluginDir, "config.toml"))
	if err != nil {
		// 文件不存在或读取失败时不禁用。
		return false
	}
	var cfg pluginEnabledConfig
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return false
	}
	if cfg.Plugin.Enabled == nil {
		return false
	}
	return !*cfg.Plugin.Enabled
}
