// Package i18n 提供极简的本地化文案查询（扁平 key → 文案）。
//
// 对应 Python 版 src/common/i18n/*（__init__.py 的 t() 与 loaders.py 的
// load_locale_catalog）。移植取舍：
//   - Python 版支持复数类别、babel 日期/数字格式化与占位符校验，这里只保留
//     “扁平字符串键值表 + {name} 占位符替换”这一最小能力；
//   - 现有代码里大量硬编码中文不打算改写，本包只服务新增文案（终端控制台等）。
//
// 文案文件位于仓库根 locales/<locale>/*.json，每个文件是扁平 JSON 对象；
// 值不是字符串的条目（例如 core.tasks_cancelled 的复数对象）会被跳过。
package i18n

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/paths"
)

// DefaultLocale 是默认语言标签（对应 Python loaders._FALLBACK_DEFAULT_LOCALE）。
const DefaultLocale = "zh-CN"

// LocaleEnv 是指定活动语言的环境变量名。
//
// 新的名称统一使用 WZAI_ 前缀；旧的 MAIBOT_LOCALE 作为弃用别名仍可读
// （兼容逻辑见 env_compat.go）。
const LocaleEnv = "WZAI_LOCALE"

// catalog 是单个语言的扁平文案表。
type catalog map[string]string

var (
	mu       sync.RWMutex
	locale   = ""
	root     = ""
	catalogs = map[string]catalog{}
	once     sync.Once
)

// normalizeLocale 规范化语言标签：去空白、下划线转连字符、语言小写、
// 两/四段区域大写（对应 Python loaders.normalize_locale）。
func normalizeLocale(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	parts := strings.Split(strings.ReplaceAll(value, "_", "-"), "-")
	out := make([]string, 0, len(parts))
	for i, part := range parts {
		if part == "" {
			continue
		}
		switch {
		case i == 0:
			out = append(out, strings.ToLower(part))
		case len(part) == 2:
			out = append(out, strings.ToUpper(part))
		case len(part) == 4:
			out = append(out, titleCase(part))
		default:
			out = append(out, part)
		}
	}
	return strings.Join(out, "-")
}

// titleCase 把四段文字（如 Hans/Hant）按 Python str.title 首字母大写。
func titleCase(part string) string {
	runes := []rune(part)
	if len(runes) == 0 {
		return part
	}
	if runes[0] >= 'A' && runes[0] <= 'Z' {
		return part
	}
	return string(runes[0]-'a'+'A') + strings.ToLower(string(runes[1:]))
}

// LocalesRoot 返回文案根目录（默认取资源目录下的 locales）。
func LocalesRoot() string {
	mu.RLock()
	custom := root
	mu.RUnlock()
	if custom != "" {
		return custom
	}
	return paths.Resource("locales")
}

// SetRoot 覆盖文案根目录（测试与打包场景使用）。
func SetRoot(dir string) {
	mu.Lock()
	root = strings.TrimSpace(dir)
	catalogs = map[string]catalog{}
	mu.Unlock()
}

// Locale 返回当前活动语言。首次调用时读取 WZAI_LOCALE
// （旧的 MAIBOT_LOCALE 作为弃用别名仍可读），
// 非法或缺失时使用 DefaultLocale（对应 Python loaders._detect_default_locale
// 的简化版：Go 版不探测系统区域设置）。
func Locale() string {
	once.Do(detectLocale)
	mu.RLock()
	defer mu.RUnlock()
	if locale == "" {
		return DefaultLocale
	}
	return locale
}

// detectLocale 从环境变量解析初始语言。
func detectLocale() {
	raw := normalizeLocale(lookupEnv(LocaleEnv, legacyLocaleEnv))
	if raw == "" {
		raw = DefaultLocale
	}
	mu.Lock()
	locale = raw
	mu.Unlock()
}

// SetLocale 切换活动语言并在文件不存在时报告错误。
func SetLocale(value string) error {
	normalized := normalizeLocale(value)
	if normalized == "" {
		return fmt.Errorf("locale 不能为空")
	}
	if _, err := loadCatalog(normalized); err != nil {
		return err
	}
	mu.Lock()
	locale = normalized
	mu.Unlock()
	return nil
}

// loadCatalog 读取 locales/<locale>/*.json 合并为扁平文案表。
//
// 对应 Python：loaders.load_locale_catalog。目录或文件缺失时返回错误，
// 由调用方决定是否回退。
func loadCatalog(target string) (catalog, error) {
	dir := filepath.Join(LocalesRoot(), target)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读取语言目录 %s 失败: %w", dir, err)
	}
	out := catalog{}
	var readErr error
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			readErr = fmt.Errorf("读取文案文件失败: %w", err)
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal(data, &raw); err != nil {
			readErr = fmt.Errorf("解析文案文件 %s 失败: %w", entry.Name(), err)
			continue
		}
		for key, value := range raw {
			if text, ok := value.(string); ok {
				out[key] = text
			}
		}
	}
	if len(out) == 0 && readErr != nil {
		return nil, readErr
	}
	return out, nil
}

// catalogFor 返回目标语言的文案表，命中缓存优先；缺失语言回退到默认语言。
func catalogFor(target string) catalog {
	if target == "" {
		target = Locale()
	}
	mu.RLock()
	cached, ok := catalogs[target]
	mu.RUnlock()
	if ok {
		return cached
	}
	loaded, err := loadCatalog(target)
	if err != nil {
		// 目标语言不可用时回退默认语言（默认语言再失败则视为空表）。
		if normalizeLocale(target) != DefaultLocale {
			return catalogFor(DefaultLocale)
		}
		loaded = catalog{}
	}
	mu.Lock()
	catalogs[target] = loaded
	mu.Unlock()
	return loaded
}

// T 查询 key 对应的文案；缺失时返回 fallback。
//
// 对应 Python：i18n.t(key)，Go 版要求显式提供 fallback（因为仓库里仍有大量
// 硬编码中文，不做全量改写）。查询顺序：当前语言 → 默认语言 zh-CN → fallback。
func T(key, fallback string) string {
	if text := lookup(Locale(), key); text != "" {
		return text
	}
	if Locale() != DefaultLocale {
		if text := lookup(DefaultLocale, key); text != "" {
			return text
		}
	}
	return fallback
}

// Tf 查询文案并替换 {name} 占位符（对应 Python formatting.format_template）。
func Tf(key, fallback string, args map[string]string) string {
	template := T(key, fallback)
	if len(args) == 0 {
		return template
	}
	for name, value := range args {
		template = strings.ReplaceAll(template, "{"+name+"}", value)
	}
	return template
}

// lookup 在指定语言目录里精确查找。
func lookup(target, key string) string {
	if key == "" {
		return ""
	}
	return catalogFor(target)[key]
}

// Has 判断 key 在当前语言（含默认语言回退）中是否存在。
func Has(key string) bool {
	return T(key, "\x00missing") != "\x00missing"
}

// Reload 清空缓存，使下一次查询重新读盘（配合配置热重载使用）。
func Reload() {
	mu.Lock()
	catalogs = map[string]catalog{}
	mu.Unlock()
}

// Reset 恢复默认语言与默认根目录，并重新读取环境变量（测试用）。
func Reset() {
	mu.Lock()
	locale = ""
	root = ""
	catalogs = map[string]catalog{}
	mu.Unlock()
	once = sync.Once{}
}
