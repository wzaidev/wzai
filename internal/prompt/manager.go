// Package prompt 加载并渲染 wzai 的 .prompt 模板。
//
// 对应 Python 版 src/prompt/prompt_manager.py：
//   - 从 prompts/<locale>/*.prompt 加载模板
//   - 支持 {{name}} 风格的变量替换（先转义为内部占位符，避免与 format 冲突）
//   - 支持嵌套引用：模板中的 {other_prompt_name} 会被递归渲染
//   - 支持自定义目录覆盖：data/custom_prompts/<locale>/*.prompt
package prompt

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/paths"
)

// 日志器。
var log = logger.Get("Prompt")

// PromptFileExt 是提示词模板文件后缀。
const PromptFileExt = ".prompt"

// DefaultLocale 是默认语言目录。
const DefaultLocale = "zh-CN"

// 内部占位符，避免 {{ }} 在 format 阶段被当作命名占位符之外的字符处理。
// 对应 Python 版的 _LEFT_BRACE / _RIGHT_BRACE。
const (
	leftBrace  = "\ufde9"
	rightBrace = "\ufdea"
)

// Prompt 是一个提示词模板实例，对应 Python 版的 Prompt。
type Prompt struct {
	Name     string
	Template string

	// mu 保护 renderCtx：渲染与上下文注册可能来自不同协程。
	mu        sync.RWMutex
	renderCtx map[string]renderFunc
	isCloned  bool
}

// renderFunc 是上下文构造函数；Python 版同时支持同步与协程，Go 版只支持同步。
type renderFunc func(promptName string) string

// NewPrompt 创建提示词实例，对应 Python 版 Prompt.__init__ 与 __post_init__。
func NewPrompt(name, template string) (*Prompt, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("prompt_name 不能为空")
	}
	if strings.TrimSpace(template) == "" {
		return nil, fmt.Errorf("template 不能为空")
	}
	tmp := strings.ReplaceAll(template, "{{", leftBrace)
	tmp = strings.ReplaceAll(tmp, "}}", rightBrace)
	if strings.Contains(tmp, "{}") {
		return nil, fmt.Errorf("模板中不允许使用未命名的占位符 '%s'", "{}")
	}
	return &Prompt{Name: name, Template: tmp, renderCtx: map[string]renderFunc{}}, nil
}

// AddContext 注册一个字符串上下文，对应 Python 版 Prompt.add_context。
//
// 同名上下文以最后一次注册为准：旧实现遇到同名直接忽略，
// 复用同一个 Prompt 实例重新渲染时会拿到过期的值。
func (p *Prompt) AddContext(name string, value string) {
	if name == "" {
		return
	}
	v := value
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.renderCtx == nil {
		p.renderCtx = map[string]renderFunc{}
	}
	p.renderCtx[name] = func(_ string) string { return v }
}

// AddContextFunc 注册一个构造函数上下文。
func (p *Prompt) AddContextFunc(name string, fn func(promptName string) string) {
	if name == "" || fn == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.renderCtx == nil {
		p.renderCtx = map[string]renderFunc{}
	}
	p.renderCtx[name] = fn
}

// Clone 克隆提示词实例，对应 Python 版 Prompt.clone。
func (p *Prompt) Clone() *Prompt {
	p.mu.RLock()
	defer p.mu.RUnlock()
	cp := &Prompt{Name: p.Name, Template: p.Template, renderCtx: make(map[string]renderFunc, len(p.renderCtx))}
	for k, v := range p.renderCtx {
		cp.renderCtx[k] = v
	}
	cp.isCloned = true
	return cp
}

// contextSnapshot 返回上下文的副本，避免渲染过程中读到并发修改的 map。
func (p *Prompt) contextSnapshot() map[string]renderFunc {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]renderFunc, len(p.renderCtx))
	for k, v := range p.renderCtx {
		out[k] = v
	}
	return out
}

// IsCloned 返回是否为克隆实例。
func (p *Prompt) IsCloned() bool { return p.isCloned }

// Manager 管理提示词模板的加载、覆盖与渲染，对应 Python 版 PromptManager。
type Manager struct {
	mu             sync.RWMutex
	prompts        map[string]*Prompt
	globalCtx      map[string]renderFunc
	promptsRoot    string
	customRoot     string
	locale         string
	loadedFromDisk bool
}

// NewManager 创建提示词管理器，默认从资源根目录下的 prompts 目录加载。
func NewManager() *Manager {
	return &Manager{
		prompts:     map[string]*Prompt{},
		globalCtx:   map[string]renderFunc{},
		promptsRoot: filepath.Join(paths.ResourceRoot(), "prompts"),
		customRoot:  filepath.Join(paths.Data(), "custom_prompts"),
		locale:      DefaultLocale,
	}
}

// NewManagerWithDirs 创建指定目录与语言的提示词管理器（测试用）。
func NewManagerWithDirs(promptsRoot, customRoot, locale string) *Manager {
	if locale == "" {
		locale = DefaultLocale
	}
	return &Manager{
		prompts:     map[string]*Prompt{},
		globalCtx:   map[string]renderFunc{},
		promptsRoot: promptsRoot,
		customRoot:  customRoot,
		locale:      canonicalLocale(locale),
	}
}

// SetLocale 设置当前语言目录。
func (m *Manager) SetLocale(locale string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if locale != "" {
		m.locale = canonicalLocale(locale)
	}
}

// canonicalLocale 把语言标签规范成磁盘目录使用的形式。
//
// 资源目录使用 "zh-CN"/"en-US" 这种大小写混合的写法，
// 直接使用 "zh_cn" 或 "zh-cn" 会找不到目录，因此这里做一次规范化。
func canonicalLocale(locale string) string {
	trimmed := strings.TrimSpace(locale)
	if trimmed == "" {
		return ""
	}
	normalized := strings.ReplaceAll(trimmed, "_", "-")
	// 与默认语言比较时忽略大小写，返回磁盘上真实使用的写法。
	if strings.EqualFold(normalized, DefaultLocale) {
		return DefaultLocale
	}
	parts := strings.Split(normalized, "-")
	if len(parts) == 2 && len(parts[1]) == 2 {
		return parts[0] + "-" + strings.ToUpper(parts[1])
	}
	return normalized
}

// AddContextConstructFunction 注册全局上下文构造函数，对应 Python 版同名方法。
func (m *Manager) AddContextConstructFunction(name string, fn func(promptName string) string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.globalCtx[name] = fn
}

// AddPrompt 注册一个提示词实例。
func (m *Manager) AddPrompt(p *Prompt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.prompts[p.Name]; ok {
		return fmt.Errorf("Prompt name '%s' 已存在", p.Name)
	}
	m.prompts[p.Name] = p
	return nil
}

// RemovePrompt 移除一个提示词实例。
func (m *Manager) RemovePrompt(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.prompts[name]; !ok {
		return fmt.Errorf("Prompt name '%s' 不存在", name)
	}
	delete(m.prompts, name)
	return nil
}

// ReplacePrompt 替换一个已存在的提示词实例。
func (m *Manager) ReplacePrompt(p *Prompt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.prompts[p.Name]; !ok {
		return fmt.Errorf("Prompt name '%s' 不存在，无法替换", p.Name)
	}
	m.prompts[p.Name] = p
	return nil
}

// GetPrompt 获取指定名称的提示词克隆，对应 Python 版 PromptManager.get_prompt。
func (m *Manager) GetPrompt(name string) (*Prompt, error) {
	m.mu.RLock()
	p, ok := m.prompts[name]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("Prompt name '%s' 不存在", name)
	}
	return p.Clone(), nil
}

// HasPrompt 判断提示词是否已注册。
func (m *Manager) HasPrompt(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.prompts[name]
	return ok
}

// Names 返回已注册的全部提示词名称（排序）。
func (m *Manager) Names() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.prompts))
	for name := range m.prompts {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Render 渲染提示词实例，对应 Python 版 render_prompt。
func (m *Manager) Render(p *Prompt) (string, error) {
	if p == nil {
		return "", fmt.Errorf("Prompt 实例为空")
	}
	if !p.isCloned {
		return "", fmt.Errorf("只能渲染通过 Manager.GetPrompt 方法获取的 Prompt 实例")
	}
	return m.render(p, 0, nil)
}

// render 递归渲染模板。
func (m *Manager) render(p *Prompt, level int, additional map[string]renderFunc) (string, error) {
	if p == nil {
		return "", fmt.Errorf("Prompt 实例为空")
	}
	if level > 10 {
		return "", fmt.Errorf("递归层级过深，可能存在循环引用")
	}
	template := strings.ReplaceAll(p.Template, "{{", leftBrace)
	template = strings.ReplaceAll(template, "}}", rightBrace)
	fields := parseFields(template)
	// 上下文快照：渲染期间不持有 Manager 锁，也避免读到并发修改的 map。
	promptCtx := p.contextSnapshot()
	globalCtx := m.globalSnapshot()
	rendered := map[string]string{}
	for _, name := range fields {
		switch {
		// 显式注册的上下文优先于同名提示词：
		// 旧实现先判断"是否存在同名提示词"，导致调用方传入的上下文被静默忽略。
		case promptCtx[name] != nil:
			rendered[name] = promptCtx[name](p.Name)
		case globalCtx[name] != nil:
			rendered[name] = globalCtx[name](p.Name)
		case additional != nil && additional[name] != nil:
			rendered[name] = additional[name](p.Name)
		case m.hasPrompt(name):
			nested, err := m.GetPrompt(name)
			if err != nil {
				return "", err
			}
			// 把当前 prompt 的上下文传递给嵌套 prompt（嵌套自身已有的上下文优先）。
			nested.mu.Lock()
			for ctxName, ctxFn := range promptCtx {
				if _, exists := nested.renderCtx[ctxName]; !exists {
					nested.renderCtx[ctxName] = ctxFn
				}
			}
			nested.mu.Unlock()
			merged := mergeFuncs(additional, promptCtx)
			text, err := m.render(nested, level+1, merged)
			if err != nil {
				return "", err
			}
			rendered[name] = text
		default:
			return "", fmt.Errorf("Prompt '%s' 中缺少必要的内容块或构建函数: '%s'", p.Name, name)
		}
	}
	out := substitute(template, rendered)
	out = strings.ReplaceAll(out, leftBrace, "{")
	out = strings.ReplaceAll(out, rightBrace, "}")
	return out, nil
}

// globalSnapshot 返回全局上下文的副本。
func (m *Manager) globalSnapshot() map[string]renderFunc {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]renderFunc, len(m.globalCtx))
	for k, v := range m.globalCtx {
		out[k] = v
	}
	return out
}

func (m *Manager) hasPrompt(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.prompts[name]
	return ok
}

// LoadPrompts 从文件加载全部提示词，对应 Python 版 load_prompts。
func (m *Manager) LoadPrompts() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	loaded := map[string]*Prompt{}
	if err := loadDir(loaded, filepath.Join(m.promptsRoot, m.locale)); err != nil {
		return fmt.Errorf("加载 %s 提示词失败: %w", m.locale, err)
	}
	// 若当前语言目录缺失，回退到默认语言。
	if len(loaded) == 0 && m.locale != DefaultLocale {
		if err := loadDir(loaded, filepath.Join(m.promptsRoot, DefaultLocale)); err != nil {
			return fmt.Errorf("加载默认语言提示词失败: %w", err)
		}
	}
	// 覆盖加载自定义提示词。
	customLocaleDir := filepath.Join(m.customRoot, m.locale)
	if _, err := os.Stat(customLocaleDir); err == nil {
		if err := loadDir(loaded, customLocaleDir); err != nil {
			return fmt.Errorf("加载自定义提示词失败: %w", err)
		}
	}
	customDefaultDir := filepath.Join(m.customRoot, DefaultLocale)
	if _, err := os.Stat(customDefaultDir); err == nil {
		if err := loadDir(loaded, customDefaultDir); err != nil {
			return fmt.Errorf("加载默认自定义提示词失败: %w", err)
		}
	}
	m.prompts = loaded
	m.loadedFromDisk = true
	log.Infof("已加载 %d 个提示词模板", len(loaded))
	return nil
}

// maxPromptFileSize 是单个提示词文件的大小上限（1MB）。
//
// 旧实现直接 os.ReadFile 整个文件，超大文件会造成无界内存占用。
const maxPromptFileSize = 1 << 20

// loadDir 从目录加载 .prompt 文件到 loaded。
func loadDir(loaded map[string]*Prompt, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		// 后缀匹配忽略大小写，与 Windows 上 Python glob 的行为保持一致。
		ext := filepath.Ext(entry.Name())
		if !strings.EqualFold(ext, PromptFileExt) {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ext)
		if strings.TrimSpace(name) == "" {
			log.Warnf("跳过无名的 Prompt 文件: %s", filepath.Join(dir, entry.Name()))
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, infoErr := entry.Info()
		if infoErr != nil {
			return fmt.Errorf("读取 Prompt 文件信息 '%s' 失败: %w", path, infoErr)
		}
		if info.Size() > maxPromptFileSize {
			log.Warnf("跳过过大的 Prompt 文件 '%s'（%d 字节，上限 %d 字节）", path, info.Size(), maxPromptFileSize)
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("读取 Prompt 文件 '%s' 失败: %w", path, err)
		}
		p, err := NewPrompt(name, string(data))
		if err != nil {
			return fmt.Errorf("加载 Prompt 文件 '%s' 失败: %w", path, err)
		}
		loaded[name] = p
	}
	return nil
}

// fieldPattern 匹配模板中的命名占位符 {name}。
var fieldPattern = regexp.MustCompile(`\{([a-zA-Z_][a-zA-Z0-9_]*)\}`)

// parseFields 返回模板中出现的全部命名占位符（去重、保序）。
func parseFields(template string) []string {
	matches := fieldPattern.FindAllStringSubmatch(template, -1)
	seen := map[string]struct{}{}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		name := m[1]
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

// substitute 把命名占位符替换为渲染结果。
func substitute(template string, values map[string]string) string {
	return fieldPattern.ReplaceAllStringFunc(template, func(match string) string {
		name := match[1 : len(match)-1]
		if v, ok := values[name]; ok {
			return v
		}
		return match
	})
}

func mergeFuncs(a, b map[string]renderFunc) map[string]renderFunc {
	out := map[string]renderFunc{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// NormalizeLocale 规范化语言标签：去空白、转小写、用 - 分隔。
// 对应 Python 版 src/common/i18n/loaders.normalize_locale 的简化版。
func NormalizeLocale(locale string) string {
	locale = strings.TrimSpace(locale)
	if locale == "" {
		return DefaultLocale
	}
	var b strings.Builder
	for _, r := range locale {
		if r == '_' || r == '-' {
			b.WriteByte('-')
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
