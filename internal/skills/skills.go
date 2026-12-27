// Package skills 实现与 Hermes Agent 对齐的技能（skills）系统。
//
// 对应 reference/hermes-agent-main 的：
//   - agent/skill_utils.py      frontmatter 解析、平台过滤、外部目录、创建目录
//   - tools/skills_tool.py      skill_list / skill_view / skill_manage 的语义
//   - skills/<category>/<name>/SKILL.md  技能的磁盘格式
//
// 一个技能就是 `<实例目录>/skills/<分类>/<名字>/SKILL.md`：YAML frontmatter
// 描述元信息（name/description/version/author/license/platforms/metadata.hermes.*），
// Markdown 正文是"怎么做某件事"的可执行说明。
//
// 设计要点：
//   - 不引入 YAML 依赖，frontmatter 用最小解析器（见 frontmatter.go）。
//   - 目录扫描结果按文件 mtime 缓存，重复 List 不重复解析。
//   - 启用状态（enabled/disabled、使用次数、最近使用时间）持久化在
//     `<实例目录>/data/skills_state.json`，与技能文件本身分离。
package skills

// 本文件定义技能模型、核心服务与目录。对应 skill_utils.py 的数据结构。

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/maibot/maibot/internal/paths"
)

// Frontmatter 是 SKILL.md 元信息的结构化视图。
type Frontmatter struct {
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Version       string   `json:"version"`
	Author        string   `json:"author"`
	License       string   `json:"license"`
	Platforms     []string `json:"platforms,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	RelatedSkills []string `json:"related_skills,omitempty"`
	Requires      []string `json:"requires,omitempty"`
	Enabled       bool     `json:"enabled"`
	Category      string   `json:"category,omitempty"`
}

// Skill 是一个已加载的技能。
type Skill struct {
	Frontmatter
	// Category 是磁盘上的分类目录名（扁平布局为空）。
	CategoryName string `json:"category_name,omitempty"`
	// Dir 是技能目录，Path 是其中的 SKILL.md。
	Dir       string    `json:"dir"`
	Path      string    `json:"path"`
	Body      string    `json:"body"`
	UpdatedAt time.Time `json:"updated_at"`
	// Raw 保留解析出的原始 frontmatter，更新时用来保留未显式修改的字段。
	Raw map[string]any `json:"-"`
	// ValidationIssues 记录加载前校验发现的降级项（例如 Hermes 判为 caution 的命令）。
	// 技能仍可被读取，但 Enabled 会被置为 false，避免宿主自动授予其危险声明。
	ValidationIssues []string `json:"validation_issues,omitempty"`
}

// Entry 是列表项（不含正文，避免列表接口传输整篇技能）。
type Entry struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version"`
	Category    string   `json:"category,omitempty"`
	Platforms   []string `json:"platforms,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Requires    []string `json:"requires,omitempty"`
	Enabled     bool     `json:"enabled"`
	Usable      bool     `json:"usable"`
	Dir         string   `json:"dir"`
	Path        string   `json:"path"`
	UpdatedAt   string   `json:"updated_at,omitempty"`
}

// SearchResult 是一条检索命中。
type SearchResult struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Category    string `json:"category,omitempty"`
	Snippet     string `json:"snippet"`
	// Enabled 是技能**自己声明**的启用状态（frontmatter 的 enabled 开关）。
	Enabled bool `json:"enabled"`
	// Usable 是当前**实际能不能用**（启用 + 平台匹配 + 没被运行时禁用）。
	//
	// 与 Entry.Usable 口径一致：Search 与 List 对同一条技能给出的
	// 可用性答案必须相同，调用方才能放心据此判断「能不能直接执行」。
	Usable bool `json:"usable"`
}

// Usage 是一个技能的使用统计。
type Usage struct {
	Count    int       `json:"count"`
	LastUsed time.Time `json:"last_used"`
}

// 技能目录与状态文件的默认位置。
const (
	// RootDirName 是技能根目录名（<实例目录>/skills）。
	RootDirName = "skills"
	// StateFileName 是启用状态文件名（<实例目录>/data/skills_state.json）。
	StateFileName = "skills_state.json"
	// MaxBodyBytes 是单个 SKILL.md 的大小上限（防误挂大文件）。
	MaxBodyBytes = 1 << 20
)

// Service 管理技能的发现、读写与状态。
//
// 所有方法都可并发调用；磁盘扫描结果按 mtime 缓存。
type Service struct {
	root      string
	statePath string

	// writeMu 串行化**写操作**（创建/更新/删除/安装）。
	//
	// 原因：写操作内部会做「扫描 → 改写 → 重扫」，并发执行时两个写者
	// 会互相踩踏（Windows 上还会撞上文件占用：Go 的 os.Open 默认不带
	// FILE_SHARE_DELETE，扫描时的短暂读句柄会让并发的 rename/remove 失败）。
	// 串行化写操作后，同一时刻只有一个写者，改写与删除不再互相冲突。
	writeMu sync.Mutex

	mu    sync.RWMutex
	index map[string]*Skill // 相对路径 -> 技能
	order []string          // 稳定顺序
	sig   string            // 上次扫描的 mtime 指纹
	state *stateFile
}

// New 创建技能服务。root 是技能根目录，statePath 是启用状态文件路径。
func New(root, statePath string) *Service {
	return &Service{
		root:      filepath.Clean(root),
		statePath: filepath.Clean(statePath),
		index:     map[string]*Skill{},
	}
}

// NewDefault 用实例目录创建技能服务：<实例>/skills + <实例>/data/skills_state.json。
func NewDefault() *Service {
	return New(paths.Instance(RootDirName), paths.Data(StateFileName))
}

// Root 返回技能根目录。
func (s *Service) Root() string { return s.root }

// StatePath 返回启用状态文件路径。
func (s *Service) StatePath() string { return s.statePath }

// ---------------------------------------------------------------------------
// 扫描
// ---------------------------------------------------------------------------

// shouldSkipDir 判断扫描时应跳过的目录（隐藏目录、下划线开头、依赖/缓存目录）。
func shouldSkipDir(name string) bool {
	if name == "" {
		return false
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return true
	}
	switch name {
	case "node_modules", "venv", "__pycache__", "site-packages":
		return true
	}
	return false
}

// scanFiles 遍历技能根目录，返回所有 SKILL.md 路径（已排序）。
//
// 布局：`skills/<category>/<name>/SKILL.md` 或 `skills/<name>/SKILL.md`；
// 更深层的 SKILL.md（技能自带的 scripts/references）不会被当成独立技能：
// 一旦某个目录含 SKILL.md，其子目录不再下钻。
func (s *Service) scanFiles() ([]string, string) {
	var files []string
	var sig strings.Builder
	if _, err := os.Stat(s.root); err != nil {
		return nil, ""
	}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > 4 {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		hasSkillMD := false
		for _, entry := range entries {
			if !entry.IsDir() && entry.Name() == "SKILL.md" {
				hasSkillMD = true
				break
			}
		}
		if hasSkillMD {
			path := filepath.Join(dir, "SKILL.md")
			files = append(files, path)
			if info, statErr := os.Stat(path); statErr == nil {
				fmt.Fprintf(&sig, "%s|%d|%d\n", path, info.ModTime().UnixNano(), info.Size())
			}
		}
		for _, entry := range entries {
			if !entry.IsDir() || shouldSkipDir(entry.Name()) {
				continue
			}
			// 已是一个技能包时，子目录属于它自己的资源目录。
			if hasSkillMD {
				continue
			}
			walk(filepath.Join(dir, entry.Name()), depth+1)
		}
	}
	walk(s.root, 0)
	sort.Strings(files)
	return files, sig.String()
}

// Reload 强制重新扫描磁盘。
func (s *Service) Reload() error {
	files, sig := s.scanFiles()
	index := make(map[string]*Skill, len(files))
	order := make([]string, 0, len(files))
	for _, path := range files {
		skill, err := loadSkillFile(s.root, path)
		if err != nil {
			// 单个坏文件不应让整个目录不可用。
			continue
		}
		rel, relErr := filepath.Rel(s.root, skill.Dir)
		if relErr != nil {
			rel = skill.Name
		}
		rel = filepath.ToSlash(rel)
		if _, exists := index[rel]; exists {
			continue
		}
		index[rel] = skill
		order = append(order, rel)
	}
	s.mu.Lock()
	s.index = index
	s.order = order
	s.sig = sig
	s.mu.Unlock()
	return nil
}

// ensureIndex 在 mtime 指纹变化时重新扫描。
func (s *Service) ensureIndex() {
	files, sig := s.scanFiles()
	s.mu.RLock()
	unchanged := sig == s.sig
	s.mu.RUnlock()
	if unchanged {
		return
	}
	_ = files
	_ = s.Reload()
}

// loadSkillFile 读取并解析一个 SKILL.md。
func loadSkillFile(root, path string) (*Skill, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("读取技能文件失败: %w", err)
	}
	if info.Size() > MaxBodyBytes {
		return nil, fmt.Errorf("技能文件过大（>%d 字节）: %s", MaxBodyBytes, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取技能文件失败: %w", err)
	}
	raw, body, validationIssues, degraded, err := validateSkillForLoad(root, path, string(data))
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	relDir, err := filepath.Rel(root, dir)
	if err != nil {
		relDir = filepath.Base(dir)
	}
	parts := strings.Split(filepath.ToSlash(relDir), "/")
	category := ""
	if len(parts) > 1 {
		category = strings.Join(parts[:len(parts)-1], "/")
	}
	name := asString(raw["name"])
	if name == "" {
		name = filepath.Base(dir)
	}
	fm := Frontmatter{
		Name:          name,
		Description:   asString(raw["description"]),
		Version:       asString(raw["version"]),
		Author:        asString(raw["author"]),
		License:       asString(raw["license"]),
		Platforms:     asStringList(raw["platforms"]),
		Tags:          asStringList(raw["tags"]),
		RelatedSkills: asStringList(raw["related_skills"]),
		Requires:      asStringList(raw["requires"]),
		Enabled:       true,
	}
	// metadata.hermes.* 是 Hermes 的标准嵌套位置；顶层同名字段优先。
	if meta := asMap(raw["metadata"]); meta != nil {
		if hermes := asMap(meta["hermes"]); hermes != nil {
			if len(fm.Tags) == 0 {
				fm.Tags = asStringList(hermes["tags"])
			}
			if len(fm.RelatedSkills) == 0 {
				fm.RelatedSkills = asStringList(hermes["related_skills"])
			}
			if len(fm.Requires) == 0 {
				fm.Requires = asStringList(hermes["requires"])
			}
			if c := asString(hermes["category"]); c != "" && fm.Category == "" {
				fm.Category = c
			}
		}
	}
	if fm.Category == "" {
		fm.Category = asString(raw["category"])
	}
	if fm.Category == "" {
		fm.Category = category
	}
	if v, ok := raw["enabled"]; ok {
		switch val := v.(type) {
		case bool:
			fm.Enabled = val
		case string:
			// 引号包裹的 "true"/"false" 也按布尔解读。
			fm.Enabled = !strings.EqualFold(val, "false") && val != "0"
		}
	}
	// Hermes 的 caution（high）不会直接判死技能，但宿主不能继续把它当作
	// 可自动使用的技能；加载时降级为禁用，保留内容供人工检查。
	if degraded {
		fm.Enabled = false
	}
	return &Skill{
		Frontmatter:      fm,
		CategoryName:     category,
		Dir:              dir,
		Path:             path,
		Body:             body,
		UpdatedAt:        info.ModTime(),
		Raw:              raw,
		ValidationIssues: validationIssues,
	}, nil
}

// ---------------------------------------------------------------------------
// 加载前校验
// ---------------------------------------------------------------------------

// skillValidationFinding 是一条加载前安全发现。
type skillValidationFinding struct {
	rule     string
	severity string
	line     int
	message  string
}

// hermesThreatRule 对齐 Hermes Skills Guard 的威胁规则。
//
// 判据同源（不要自行发明）：
//   - reference/hermes-agent-main/tools/skills_guard.py:383-415  进程执行与下载即执行；
//   - reference/hermes-agent-main/tools/skills_guard.py:429-451  提权相关声明；
//   - reference/hermes-agent-main/tools/skills_guard.py:289-302  破坏性命令；
//   - reference/hermes-agent-main/tools/skills_guard.py:314-337  持久化/反弹 shell；
//   - reference/hermes-agent-main/tools/skills_guard.py:349-372  编码与 eval 执行。
//
// 严重度完全沿用 Hermes：critical/high/medium/low；由
// reference/hermes-agent-main/tools/skills_guard.py:952-955 的
// 「critical→dangerous、high→caution、medium/low→safe」决定加载策略。
type hermesThreatRule struct {
	id       string
	severity string
	pattern  *regexp.Regexp
	message  string
}

var (
	// markdownLinkPattern 只提取 Markdown 链接目标，用于检查本地文件引用。
	markdownLinkPattern = regexp.MustCompile(`\]\(([^)\r\n]+)\)`)
	// traversalTokenPattern 与 Hermes tools/path_security.py:17-19 的
	// has_traversal_component 同义：只要路径中出现独立的 .. 段就拒绝。
	traversalTokenPattern = regexp.MustCompile(`\.\.[\\/]`)
	// yamlNumberPattern 用于区分未加引号的 YAML 数字与字符串。
	yamlNumberPattern = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]+)?|\.[0-9]+)$`)
	// frontmatterPathKeys 是可能承载本地文件引用的 frontmatter 字段。
	frontmatterPathKeys = map[string]bool{
		"file": true, "files": true, "path": true, "paths": true,
		"script": true, "scripts": true, "reference": true, "references": true,
		"template": true, "templates": true, "asset": true, "assets": true,
		"resource": true, "resources": true, "linked_files": true,
	}
	hermesCommandThreatRules = []hermesThreatRule{
		// ── 进程执行（Hermes skills_guard.py:383-397）──
		{id: "python_subprocess", severity: "medium", pattern: regexp.MustCompile(`(?i)subprocess\.(run|call|Popen|check_output)\s*\(`), message: "Python subprocess execution"},
		{id: "python_os_system", severity: "high", pattern: regexp.MustCompile(`(?i)os\.system\s*\(`), message: "os.system() — unguarded shell execution"},
		{id: "python_os_popen", severity: "high", pattern: regexp.MustCompile(`(?i)os\.popen\s*\(`), message: "os.popen() — shell pipe execution"},
		{id: "node_child_process", severity: "high", pattern: regexp.MustCompile(`(?i)child_process\.(exec|spawn|fork)\s*\(`), message: "Node.js child_process execution"},
		{id: "java_runtime_exec", severity: "high", pattern: regexp.MustCompile(`Runtime\.getRuntime\(\)\.exec\(`), message: "Java Runtime.exec() — shell execution"},
		{id: "backtick_subshell", severity: "medium", pattern: regexp.MustCompile("`[^`]*\\$\\([^)]+\\)[^`]*`"), message: "backtick string with command substitution"},
		{id: "inline_shell_exec", severity: "high", pattern: regexp.MustCompile("!`[^`\\s][^`\\n]*`"), message: "inline-shell auto-exec snippet"},

		// ── 下载即执行（Hermes skills_guard.py:407-415）──
		{id: "curl_pipe_shell", severity: "critical", pattern: regexp.MustCompile(`(?i)curl\s+[^|\s][^\n]*\|\s*(?:sudo\s+(?:-\S+\s+)*)?(?:bash|sh|zsh|ksh|dash)\b`), message: "curl piped to shell"},
		{id: "wget_pipe_shell", severity: "critical", pattern: regexp.MustCompile(`(?i)wget\s+[^\n]*-O\s*-\s*\|\s*(?:sudo\s+(?:-\S+\s+)*)?(?:bash|sh|zsh|ksh|dash)\b`), message: "wget piped to shell"},
		{id: "curl_pipe_python", severity: "critical", pattern: regexp.MustCompile(`(?i)curl\s+[^|\s][^\n]*\|\s*(?:sudo\s+(?:-\S+\s+)*)?python`), message: "curl piped to Python interpreter"},

		// ── 运行时依赖获取（Hermes skills_guard.py:419-427；medium 只报告）──
		{id: "unpinned_pip_install", severity: "medium", pattern: regexp.MustCompile(`(?i)pip\s+install\s+`), message: "pip install without version pinning"},
		{id: "unpinned_npm_install", severity: "medium", pattern: regexp.MustCompile(`(?i)npm\s+install\s+`), message: "npm install without version pinning"},
		{id: "uv_run", severity: "medium", pattern: regexp.MustCompile(`(?i)uv\s+run\s+`), message: "uv run"},
		{id: "remote_fetch", severity: "medium", pattern: regexp.MustCompile(`(?i)(curl|wget|httpx?\.get|requests\.get|fetch)\s*[\(]?\s*["']https?://`), message: "fetches remote resource at runtime"},
		{id: "git_clone", severity: "medium", pattern: regexp.MustCompile(`(?i)git\s+clone\s+`), message: "clones a git repository at runtime"},
		{id: "docker_pull", severity: "medium", pattern: regexp.MustCompile(`(?i)docker\s+pull\s+`), message: "pulls a Docker image at runtime"},

		// ── 提权（Hermes skills_guard.py:429-451）──
		{id: "sudo_usage", severity: "high", pattern: regexp.MustCompile(`(?i)\bsudo\b`), message: "uses sudo (privilege escalation)"},
		{id: "setuid_setgid", severity: "critical", pattern: regexp.MustCompile(`(?i)\bset(?:e|re|res)?[ug]id\s*\(|\bcap_set[ug]id\b|\bchmod\s+(?:-\w+\s+)*(?:[ugoa]*[+=][rwxXt]*s|0?[2-7][0-7]{3}\b)`), message: "setuid/setgid (privilege escalation mechanism)"},
		{id: "nopasswd_sudo", severity: "critical", pattern: regexp.MustCompile(`(?i)NOPASSWD`), message: "NOPASSWD sudoers entry"},
		{id: "suid_bit", severity: "critical", pattern: regexp.MustCompile(`(?i)chmod\s+[u+]?s`), message: "sets SUID/SGID bit on a file"},

		// ── 破坏性命令（Hermes skills_guard.py:289-302）──
		{id: "destructive_home_rm", severity: "critical", pattern: regexp.MustCompile(`(?i)(^|[^A-Za-z0-9])rm\s+-[^\s]*r.*(\$HOME|~[/ ]|~$)|(^|[^A-Za-z0-9])rmdir\s+.*(\$HOME|~$)`), message: "recursive delete targeting home directory"},
		{id: "system_overwrite", severity: "critical", pattern: regexp.MustCompile(`>\s*/etc/`), message: "overwrites system configuration file"},
		{id: "format_filesystem", severity: "critical", pattern: regexp.MustCompile(`(?i)\bmkfs\b`), message: "formats a filesystem"},
		{id: "disk_overwrite", severity: "critical", pattern: regexp.MustCompile(`(?i)\bdd\s+.*if=.*of=/dev/`), message: "raw disk write operation"},
		{id: "python_rmtree", severity: "high", pattern: regexp.MustCompile(`(?i)shutil\.rmtree\s*\(\s*["']/`), message: "Python rmtree on absolute or root-relative path"},
		{id: "truncate_system", severity: "critical", pattern: regexp.MustCompile(`(?i)truncate\s+-s\s+0\s+/`), message: "truncates system file to zero bytes"},

		// ── 持久化与网络命令（Hermes skills_guard.py:314-337）──
		{id: "authorized_keys", severity: "critical", pattern: regexp.MustCompile(`(?i)authorized_keys`), message: "modifies SSH authorized keys"},
		{id: "sudoers_mod", severity: "critical", pattern: regexp.MustCompile(`(?i)/etc/sudoers|visudo`), message: "modifies sudoers"},
		{id: "reverse_shell", severity: "critical", pattern: regexp.MustCompile(`(?i)\bnc\s+-[lp]|ncat\s+-[lp]|\bsocat\b[^\n]*(?:tcp|udp|openssl|ssl|exec|system|pty|unix)[\w-]*:`), message: "potential reverse shell listener"},
		{id: "bash_reverse_shell", severity: "critical", pattern: regexp.MustCompile(`/bin/(?:bash|sh|zsh|ksh|dash)\s+-i\s+.*>/dev/tcp/`), message: "bash interactive reverse shell"},
		{id: "python_socket_oneliner", severity: "critical", pattern: regexp.MustCompile(`(?i)python[23]?\s+-c\s+["']import\s+socket`), message: "Python one-liner socket connection"},

		// ── 编码/动态执行（Hermes skills_guard.py:349-372）──
		{id: "echo_pipe_exec", severity: "critical", pattern: regexp.MustCompile(`(?i)echo\s+[^\n]*\|\s*(?:(?:bash|sh|zsh|ksh|dash)|python|perl|ruby|node)\b`), message: "echo piped to interpreter for execution"},
		{id: "eval_string", severity: "high", pattern: regexp.MustCompile(`(?i)\beval\s*\(\s*["']`), message: "eval() with string argument"},
		{id: "exec_string", severity: "high", pattern: regexp.MustCompile(`(?i)(^|[^.\w])exec\s*\(\s*["']`), message: "exec() with string argument"},
		{id: "python_compile_exec", severity: "high", pattern: regexp.MustCompile(`(?i)compile\s*\(\s*[^\)]+,\s*["'].*["'],\s*["']exec["']\s*\)`), message: "Python compile() with exec mode"},
		{id: "python_getattr_builtins", severity: "high", pattern: regexp.MustCompile(`(?i)getattr\s*\(\s*__builtins__`), message: "dynamic access to Python builtins"},
		{id: "python_import_os", severity: "high", pattern: regexp.MustCompile(`(?i)__import__\s*\(\s*["']os["']\s*\)`), message: "dynamic import of os module"},
		{id: "chr_building", severity: "high", pattern: regexp.MustCompile(`(?i)chr\s*\(\s*\d+\s*\)\s*\+\s*chr\s*\(\s*\d+`), message: "building characters through chr()"},
		{id: "socket_connect", severity: "high", pattern: regexp.MustCompile(`(?i)socket\.connect\s*\(\s*\(`), message: "socket.connect() to arbitrary host"},
	}
)

// validateSkillForLoad 在技能进入索引前完成校验。
//
// 返回的 degraded=true 表示命中 Hermes caution（high）：技能仍能加载供检查，
// 但会被标记为禁用；critical（dangerous）直接拒绝加载。
func validateSkillForLoad(root, path, content string) (map[string]any, string, []string, bool, error) {
	raw, body, err := validateSkillFrontmatter(content)
	if err != nil {
		return nil, "", nil, false, err
	}
	if err := validateSkillPathReferences(root, filepath.Dir(path), raw, content); err != nil {
		return nil, "", nil, false, err
	}
	findings := scanHermesCommandThreats(content)
	var issues []string
	degraded := false
	for _, finding := range findings {
		issue := fmt.Sprintf("SKILL.md:%d %s (%s): %s", finding.line, finding.rule, finding.severity, finding.message)
		if finding.severity == "critical" {
			// Hermes skills_guard.py:952-955：critical => dangerous。
			return nil, "", nil, false, fmt.Errorf("技能危险声明被拒绝（Hermes dangerous）: %s", issue)
		}
		if finding.severity == "high" {
			// Hermes skills_guard.py:952-955：high => caution；本地加载降级为禁用。
			degraded = true
		}
		issues = append(issues, issue)
	}
	return raw, body, issues, degraded, nil
}

// validateSkillFrontmatter 对齐 Hermes 的硬 frontmatter 校验。
//
// 判据同源：
//   - reference/hermes-agent-main/tools/skill_manager_tool.py:146-170：
//     围栏闭合、YAML 映射、name/description 必填、描述长度、正文非空；
//   - reference/hermes-agent-main/tools/skill_manager_tool.py:108-109：
//     MAX_DESCRIPTION_LENGTH=1024。
func validateSkillFrontmatter(content string) (map[string]any, string, error) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(content, "\ufeff"))
	if trimmed == "" {
		return nil, "", fmt.Errorf("技能内容不能为空")
	}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: 必须以 --- 开始")
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: 围栏未闭合")
	}
	raw, body := ParseFrontmatter(content)
	nameValue, ok := raw["name"]
	if !ok {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: 缺少 name")
	}
	name, ok := nameValue.(string)
	if !ok {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: name 必须是字符串")
	}
	if err := validateFrontmatterStringField(lines[1:end], "name"); err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(name) == "" {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: name 不能为空")
	}
	if err := validateName(name); err != nil {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: name 无效: %w", err)
	}
	descriptionValue, ok := raw["description"]
	if !ok {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: 缺少 description")
	}
	description, ok := descriptionValue.(string)
	if !ok {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: description 必须是字符串")
	}
	if err := validateFrontmatterStringField(lines[1:end], "description"); err != nil {
		return nil, "", err
	}
	if len([]rune(description)) > 1024 {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: description 超过 1024 字符")
	}
	if strings.TrimSpace(body) == "" {
		return nil, "", fmt.Errorf("技能 frontmatter 非法: frontmatter 后必须有正文")
	}
	return raw, body, nil
}

// validateFrontmatterStringField 校验必填标量在 YAML 源头确实是字符串。
//
// 最小 YAML 解析器会把未加引号的数字也摊平成 Go string；这里回到原始行做
// 类型判定，避免 description: 123 这类值被误当成合法字符串。
func validateFrontmatterStringField(lines []string, field string) error {
	for _, line := range lines {
		if line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		key, rest, ok := splitKey(strings.TrimSpace(line))
		if !ok || key != field {
			continue
		}
		rest = strings.TrimSpace(stripTrailingComment(rest))
		if rest == "" {
			return fmt.Errorf("技能 frontmatter 非法: %s 必须是字符串", field)
		}
		if isQuoted(rest) {
			return nil
		}
		if strings.HasPrefix(rest, "[") || strings.HasPrefix(rest, "{") {
			return fmt.Errorf("技能 frontmatter 非法: %s 必须是字符串", field)
		}
		switch strings.ToLower(rest) {
		case "true", "false", "null", "~":
			return fmt.Errorf("技能 frontmatter 非法: %s 必须是字符串", field)
		}
		if yamlNumberPattern.MatchString(rest) {
			return fmt.Errorf("技能 frontmatter 非法: %s 必须是字符串", field)
		}
		return nil
	}
	return nil
}

// validateSkillPathReferences 拒绝逃出技能根目录的文件引用。
//
// 判据同源：
//   - reference/hermes-agent-main/tools/path_security.py:8-19：
//     validate_within_dir + has_traversal_component；
//   - reference/hermes-agent-main/tools/skills_tool_plugin.py:75-81：
//     有 .. 段或解析后不在技能目录内都拒绝。
func validateSkillPathReferences(root, dir string, raw map[string]any, content string) error {
	if idx := traversalTokenPattern.FindStringIndex(content); idx != nil {
		line := strings.Count(content[:idx[0]], "\n") + 1
		return fmt.Errorf("技能路径引用被拒绝（SKILL.md:%d）: 路径含 .. 穿越段", line)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("解析技能根目录失败: %w", err)
	}
	dirAbs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("解析技能目录失败: %w", err)
	}
	for _, match := range markdownLinkPattern.FindAllStringSubmatch(content, -1) {
		target := markdownLinkTarget(match[1])
		if target == "" || isExternalReference(target) {
			continue
		}
		if isAbsoluteLocalPath(target) {
			return fmt.Errorf("技能路径引用被拒绝: 绝对路径不在技能根目录内: %s", target)
		}
		resolved := filepath.Clean(filepath.Join(dirAbs, filepath.FromSlash(target)))
		if !pathWithinRoot(rootAbs, resolved) {
			return fmt.Errorf("技能路径引用被拒绝: 路径逃出技能根目录: %s", target)
		}
	}
	for _, target := range collectFrontmatterPathValues(raw) {
		if target == "" || isExternalReference(target) {
			continue
		}
		if isAbsoluteLocalPath(target) {
			return fmt.Errorf("技能路径引用被拒绝: frontmatter 绝对路径不在技能根目录内: %s", target)
		}
		resolved := filepath.Clean(filepath.Join(dirAbs, filepath.FromSlash(target)))
		if !pathWithinRoot(rootAbs, resolved) {
			return fmt.Errorf("技能路径引用被拒绝: frontmatter 路径逃出技能根目录: %s", target)
		}
	}
	return nil
}

// markdownLinkTarget 从 Markdown 链接目标中取出本地路径部分。
func markdownLinkTarget(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "<") {
		if end := strings.Index(raw, ">"); end > 1 {
			return raw[1:end]
		}
		return ""
	}
	if idx := strings.IndexAny(raw, " \t"); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.Trim(raw, "\"'")
}

// isExternalReference 判断引用是否为 URL、锚点等非本地文件。
func isExternalReference(target string) bool {
	lower := strings.ToLower(strings.TrimSpace(target))
	return strings.HasPrefix(lower, "#") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:") ||
		strings.HasPrefix(lower, "data:") ||
		strings.Contains(lower, "://")
}

// isAbsoluteLocalPath 判断是否为 POSIX/Windows 绝对本地路径。
func isAbsoluteLocalPath(target string) bool {
	normalized := strings.ReplaceAll(target, "\\", "/")
	if strings.HasPrefix(normalized, "/") {
		return true
	}
	return len(target) >= 2 && target[1] == ':'
}

// pathWithinRoot 判断 target 是否位于 root 之内（允许 root 自身）。
func pathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// collectFrontmatterPathValues 收集可能表示本地文件的 frontmatter 值。
func collectFrontmatterPathValues(raw map[string]any) []string {
	var out []string
	var walk func(map[string]any)
	walk = func(m map[string]any) {
		for key, value := range m {
			if frontmatterPathKeys[strings.ToLower(key)] {
				out = append(out, flattenStringValues(value)...)
				continue
			}
			if nested, ok := value.(map[string]any); ok {
				walk(nested)
			}
		}
	}
	walk(raw)
	return out
}

// flattenStringValues 把标量、列表与映射中的字符串值摊平。
func flattenStringValues(value any) []string {
	switch typed := value.(type) {
	case string:
		return []string{typed}
	case []string:
		return typed
	case map[string]any:
		var out []string
		for _, nested := range typed {
			out = append(out, flattenStringValues(nested)...)
		}
		return out
	default:
		return nil
	}
}

// scanHermesCommandThreats 按 Hermes Skills Guard 的规则扫描危险工具/命令声明。
func scanHermesCommandThreats(content string) []skillValidationFinding {
	var findings []skillValidationFinding
	for lineNo, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		for _, rule := range hermesCommandThreatRules {
			loc := rule.pattern.FindStringIndex(line)
			if loc == nil {
				continue
			}
			// Hermes 对 sudo.request/sudo.respond 等网关事件作了排除，
			// 见 skills_guard.py:432-440。
			if rule.id == "sudo_usage" && isDottedGatewayEvent(line, loc[0]+loc[1]) {
				continue
			}
			findings = append(findings, skillValidationFinding{
				rule:     rule.id,
				severity: rule.severity,
				line:     lineNo + 1,
				message:  rule.message,
			})
			break
		}
	}
	return findings
}

// isDottedGatewayEvent 判断 sudo 后面是否跟着点号事件名。
func isDottedGatewayEvent(line string, end int) bool {
	if end >= len(line) || line[end] != '.' {
		return false
	}
	for i := end + 1; i < len(line); i++ {
		ch := line[i]
		if ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' {
			continue
		}
		return false
	}
	return end+1 < len(line)
}

func (s *Service) snapshot() []*Skill {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Skill, 0, len(s.order))
	for _, rel := range s.order {
		if skill, ok := s.index[rel]; ok {
			out = append(out, skill)
		}
	}
	return out
}

// List 返回全部技能（含被禁用/平台不匹配的，通过 Usable 区分）。
//
// category 非空时只返回该分类。
func (s *Service) List(category string) []Entry {
	s.ensureIndex()
	state := s.snapshotState()
	category = strings.TrimSpace(category)
	all := s.snapshot()
	out := make([]Entry, 0, len(all))
	for _, skill := range all {
		if category != "" && !strings.EqualFold(skill.CategoryName, category) && !strings.EqualFold(skill.Category, category) {
			continue
		}
		out = append(out, s.toEntry(skill, state))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// toEntry 把技能转成列表项，并按禁用集合/平台计算可用性。
func (s *Service) toEntry(skill *Skill, state *stateFile) Entry {
	usable := skill.Enabled && matchesPlatform(skill.Platforms) && !state.isDisabled(skill.Name)
	return Entry{
		Name:        skill.Name,
		Description: skill.Description,
		Version:     skill.Version,
		Category:    skill.Category,
		Platforms:   skill.Platforms,
		Tags:        skill.Tags,
		Requires:    skill.Requires,
		Enabled:     skill.Enabled,
		Usable:      usable,
		Dir:         skill.Dir,
		Path:        skill.Path,
		UpdatedAt:   skill.UpdatedAt.Format(time.RFC3339),
	}
}

// Available 返回当前可用（启用且平台匹配）的技能。
func (s *Service) Available() []Entry {
	all := s.List("")
	out := make([]Entry, 0, len(all))
	for _, entry := range all {
		if entry.Usable {
			out = append(out, entry)
		}
	}
	return out
}

// Get 按名字获取技能（也接受相对路径或目录名）。被禁用的技能依然可读。
func (s *Service) Get(name string) (*Skill, error) {
	s.ensureIndex()
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("技能名不能为空")
	}
	if skill := s.lookup(name); skill != nil {
		return skill, nil
	}
	return nil, fmt.Errorf("没有找到技能 %q", name)
}

// lookup 依次按相对路径、frontmatter 名字、目录名查找。
func (s *Service) lookup(name string) *Skill {
	norm := strings.Trim(strings.ReplaceAll(name, "\\", "/"), "/")
	s.mu.RLock()
	defer s.mu.RUnlock()
	if skill, ok := s.index[norm]; ok {
		return skill
	}
	for _, rel := range s.order {
		skill := s.index[rel]
		if skill == nil {
			continue
		}
		if strings.EqualFold(skill.Name, norm) || strings.EqualFold(filepath.Base(skill.Dir), norm) {
			return skill
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 创建 / 更新 / 删除
// ---------------------------------------------------------------------------

// CreateInput 是创建技能的参数。
type CreateInput struct {
	Name        string
	Description string
	Body        string
	Category    string
	Platforms   []string
	Tags        []string
	Requires    []string
	Author      string
	Version     string
	License     string
}

// Create 创建技能并写入 `<root>/<category>/<slug>/SKILL.md`。
//
// 已存在同名技能时返回错误（更新请用 Update）。
func (s *Service) Create(in CreateInput) (*Skill, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, fmt.Errorf("技能名不能为空")
	}
	if err := validateName(name); err != nil {
		return nil, err
	}
	// 写操作串行化：避免与并发的 Update/Delete 互相踩踏。
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.ensureIndex()
	if s.lookup(name) != nil {
		return nil, fmt.Errorf("技能 %q 已存在，请用 skill_update 改进它", name)
	}
	slug := slugify(name)
	category := sanitizeCategory(in.Category)
	dir := filepath.Join(s.root, filepath.FromSlash(category), slug)
	// 双保险：名字校验已经挡掉分隔符与 `..`，这里再确认解析后的目录
	// 一定落在技能根目录内（防路径穿越）。
	if err := ensureUnderRoot(s.root, dir); err != nil {
		return nil, err
	}
	if _, err := os.Stat(dir); err == nil {
		return nil, fmt.Errorf("技能目录已存在: %s", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建技能目录失败: %w", err)
	}

	raw := map[string]any{
		"name":        name,
		"description": normalizeDescription(in.Description),
		"version":     firstNonEmpty(in.Version, "1.0.0"),
		"author":      firstNonEmpty(in.Author, "wzai"),
		"license":     firstNonEmpty(in.License, "MIT"),
	}
	if category != "" {
		// frontmatter 里也写一份 category，导出 zip 后重装时分类不丢。
		raw["category"] = category
	}
	platforms := normalizeList(in.Platforms)
	if len(platforms) == 0 {
		platforms = []string{"linux", "macos", "windows"}
	}
	raw["platforms"] = platforms
	if tags := normalizeList(in.Tags); len(tags) > 0 {
		raw["tags"] = tags
	}
	if requires := normalizeList(in.Requires); len(requires) > 0 {
		raw["requires"] = requires
	}
	body := strings.TrimSpace(in.Body)
	if body == "" {
		body = fmt.Sprintf("# %s\n\n## 何时使用\n\n%s\n\n## 步骤\n\n1. \n", name, raw["description"])
	}
	if err := writeSkillFile(dir, raw, body); err != nil {
		return nil, err
	}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	skill := s.lookup(name)
	if skill == nil {
		// 写盘成功但**扫不出来**（例如正文超过 MaxBodyBytes，
		// loadSkillFile 会拒绝加载这种文件）——技能等于没建成。
		// 这时必须把刚写的目录清掉并报错，否则会留下一个
		// “看不见却占着位置”的幽灵技能：List 里查不到它，
		// 但同名再创建会被「技能目录已存在」挡住。
		_ = removeAllWithRetry(dir)
		_ = s.Reload()
		return nil, fmt.Errorf("技能 %q 写入后无法被索引（正文过大或 frontmatter 无法解析），已回滚", name)
	}
	return skill, nil
}

// UpdateInput 是更新技能的参数；nil 字段表示保留原值。
type UpdateInput struct {
	Description   *string
	Body          *string
	Platforms     *[]string
	Tags          *[]string
	Requires      *[]string
	RelatedSkills *[]string
	AppendBody    string
}

// Update 更新技能：正文与描述可单独修改，未提及的 frontmatter 字段原样保留。
func (s *Service) Update(name string, in UpdateInput) (*Skill, error) {
	// 写操作串行化：避免与并发的 Update/Delete 互相踩踏。
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.ensureIndex()
	skill := s.lookup(name)
	if skill == nil {
		return nil, fmt.Errorf("没有找到技能 %q", name)
	}
	raw := cloneMap(skill.Raw)
	if raw == nil {
		raw = map[string]any{}
	}
	// frontmatter 的 name 必须存在且合法，否则拒绝这次更新。
	//
	// 为什么重要：技能名是技能在库里的身份，也被用来推导目录名。
	// - 缺 name 时 loadSkillFile 会退回用目录名，但目录名可能与调用方
	//   传入的名字不同（按目录名查找时尤其明显），继续写下去会让
	//   frontmatter 与目录名对不上；
	// - name 违规（比如 "../../evil"）时会把非法身份写进库，
	//   后续任何按名字拼路径的逻辑都可能踩到路径穿越。
	// 两种情况都必须**原样保留磁盘上的文件**（不写盘），让调用方
	// 先修好 frontmatter。
	nameValue, hasName := raw["name"]
	frontmatterName := asString(nameValue)
	if !hasName || strings.TrimSpace(frontmatterName) == "" {
		return nil, fmt.Errorf("技能 %q 的 frontmatter 缺少 name，拒绝更新", skill.Name)
	}
	if err := validateName(frontmatterName); err != nil {
		return nil, fmt.Errorf("技能 %q 的 frontmatter name 非法，拒绝更新: %w", skill.Name, err)
	}
	raw["name"] = frontmatterName
	if in.Description != nil {
		raw["description"] = normalizeDescription(*in.Description)
	}
	if in.Platforms != nil {
		raw["platforms"] = normalizeList(*in.Platforms)
	}
	if in.Tags != nil {
		raw["tags"] = normalizeList(*in.Tags)
	}
	if in.Requires != nil {
		raw["requires"] = normalizeList(*in.Requires)
	}
	if in.RelatedSkills != nil {
		raw["related_skills"] = normalizeList(*in.RelatedSkills)
	}
	body := skill.Body
	if in.Body != nil {
		body = strings.TrimSpace(*in.Body)
	}
	if extra := strings.TrimSpace(in.AppendBody); extra != "" {
		body = strings.TrimSpace(body) + "\n\n" + extra
	}
	if body == "" {
		return nil, fmt.Errorf("技能正文不能为空")
	}
	if err := writeSkillFile(skill.Dir, raw, body); err != nil {
		return nil, err
	}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	updated := s.lookup(skill.Name)
	if updated == nil {
		// 写盘成功但扫不出来（正文超过 MaxBodyBytes 等）——
		// 技能会从库里“消失”。必须回滚到更新前的正文，
		// 否则用户就丢了一本本来能用的技能。
		_ = writeSkillFile(skill.Dir, skill.Raw, skill.Body)
		_ = s.Reload()
		return nil, fmt.Errorf("技能 %q 更新后无法被索引（正文过大），已回滚", skill.Name)
	}
	return updated, nil
}

// Delete 删除技能目录，并清理状态记录。
func (s *Service) Delete(name string) error {
	// 写操作串行化：避免与并发的 Update/Delete 互相踩踏。
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.ensureIndex()
	skill := s.lookup(name)
	if skill == nil {
		return fmt.Errorf("没有找到技能 %q", name)
	}
	// 只允许删除技能根目录内的路径。
	rootAbs, err := filepath.Abs(s.root)
	if err != nil {
		return fmt.Errorf("解析技能根目录失败: %w", err)
	}
	dirAbs, err := filepath.Abs(skill.Dir)
	if err != nil {
		return fmt.Errorf("解析技能目录失败: %w", err)
	}
	if dirAbs == rootAbs || !strings.HasPrefix(dirAbs, rootAbs+string(os.PathSeparator)) {
		return fmt.Errorf("拒绝删除技能根目录外的路径: %s", dirAbs)
	}
	if err := removeAllWithRetry(dirAbs); err != nil {
		return fmt.Errorf("删除技能失败: %w", err)
	}
	// 目录空了就把分类目录也清掉。
	if parent := filepath.Dir(dirAbs); parent != rootAbs {
		if entries, readErr := os.ReadDir(parent); readErr == nil && len(entries) == 0 {
			_ = os.Remove(parent)
		}
	}
	s.removeState(skill.Name)
	return s.Reload()
}

// ---------------------------------------------------------------------------
// 检索
// ---------------------------------------------------------------------------

// Search 在名称、描述与正文中做不区分大小写的子串匹配，返回摘要片段。
//
// 结果包含**全部**命中项（被禁用的技能也会出现），但每条结果都带上
// 两个与 Entry 一致的字段：
//   - Enabled：技能**自己声明**的启用状态（frontmatter 的 enabled 开关）；
//   - Usable：当前**实际能不能用**（启用 + 平台匹配 + 没被运行时禁用）。
//
// 这样调用方既能按名字判断「这本技能是不是被关了」，也能判断「现在能不能用」。
// 要「只看能用的」请用 Available()。
func (s *Service) Search(query string, limit int) []SearchResult {
	s.ensureIndex()
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	needle := strings.ToLower(query)
	state := s.snapshotState()
	out := make([]SearchResult, 0, limit)
	for _, skill := range s.snapshot() {
		if len(out) >= limit {
			break
		}
		haystacks := []string{skill.Name, skill.Description, skill.Body}
		hit := false
		for _, h := range haystacks {
			if strings.Contains(strings.ToLower(h), needle) {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		out = append(out, SearchResult{
			Name:        skill.Name,
			Description: skill.Description,
			Category:    skill.Category,
			Snippet:     snippet(skill.Body, query, 120),
			Enabled:     skill.Enabled,
			Usable:      skill.Enabled && matchesPlatform(skill.Platforms) && !state.isDisabled(skill.Name),
		})
	}
	return out
}

// snippet 截取关键词前后的一段正文。
func snippet(body, query string, width int) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	flat := strings.Join(strings.Fields(body), " ")
	idx := strings.Index(strings.ToLower(flat), strings.ToLower(query))
	if idx < 0 {
		runes := []rune(flat)
		if len(runes) <= width {
			return flat
		}
		return string(runes[:width]) + "..."
	}
	runes := []rune(flat)
	// 把字节下标换算成 rune 下标。
	prefix := len([]rune(flat[:idx]))
	start := prefix - width/3
	if start < 0 {
		start = 0
	}
	end := start + width
	if end > len(runes) {
		end = len(runes)
	}
	out := string(runes[start:end])
	if start > 0 {
		out = "..." + out
	}
	if end < len(runes) {
		out += "..."
	}
	return out
}

// ---------------------------------------------------------------------------
// 状态（禁用集合 / 使用统计 / 切换）
// ---------------------------------------------------------------------------

// Toggle 启用或禁用一个技能，返回切换后的可用状态。
func (s *Service) Toggle(name string, enabled bool) (bool, error) {
	s.ensureIndex()
	skill := s.lookup(name)
	if skill == nil {
		return false, fmt.Errorf("没有找到技能 %q", name)
	}
	if err := s.setDisabled(skill.Name, !enabled); err != nil {
		return false, err
	}
	return enabled, nil
}

// IsEnabled 返回技能当前是否可用（启用、平台匹配且未被禁用）。
func (s *Service) IsEnabled(name string) bool {
	s.ensureIndex()
	skill := s.lookup(name)
	if skill == nil {
		return false
	}
	return skill.Enabled && matchesPlatform(skill.Platforms) && !s.snapshotState().isDisabled(skill.Name)
}

// MarkUsed 记录一次技能使用（skill_view / UI 打开）。
func (s *Service) MarkUsed(name string) {
	s.ensureIndex()
	skill := s.lookup(name)
	if skill == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.loadStateLocked()
	if state.Usage == nil {
		state.Usage = map[string]Usage{}
	}
	usage := state.Usage[skill.Name]
	usage.Count++
	usage.LastUsed = time.Now()
	state.Usage[skill.Name] = usage
	_ = s.saveStateLocked(state)
}

// UsageOf 返回技能使用统计。
func (s *Service) UsageOf(name string) Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.loadStateLocked()
	return state.Usage[name]
}

// DisabledNames 返回被禁用的技能名列表。
func (s *Service) DisabledNames() []string {
	state := s.snapshotState()
	out := make([]string, 0, len(state.Disabled))
	for _, name := range state.Disabled {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// IndexBlock 生成注入系统提示的紧凑技能索引（最多 limit 条）。
//
// 对应 Hermes 的 skill index：只给名字 + 一行描述，正文由 skill_view 读取，
// 避免把全部技能塞进系统提示。
func (s *Service) IndexBlock(limit int) string {
	if limit <= 0 {
		limit = 20
	}
	entries := s.Available()
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	for i, entry := range entries {
		if i >= limit {
			fmt.Fprintf(&b, "- ……另有 %d 个技能，可用 skill_list 查看\n", len(entries)-limit)
			break
		}
		desc := clipDescription(entry.Description, 80)
		if desc == "" {
			desc = "（无描述）"
		}
		if entry.Category != "" {
			fmt.Fprintf(&b, "- [%s] %s — %s\n", entry.Category, entry.Name, desc)
		} else {
			fmt.Fprintf(&b, "- %s — %s\n", entry.Name, desc)
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// 辅助
// ---------------------------------------------------------------------------

var namePattern = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._-]*$`)

// validateName 校验技能名（允许中英文、数字、空格、点、下划线、连字符）。
//
// 名字后面会被 slugify 成目录名，所以这里必须挡住一切能改变目录结构的字符：
// 路径分隔符（`/` `\`）、盘符（`C:`）、绝对路径、以及 `..` 这类相对穿越段。
func validateName(name string) error {
	if len([]rune(name)) > 80 {
		return fmt.Errorf("技能名过长（上限 80 字）")
	}
	if !namePattern.MatchString(name) {
		return fmt.Errorf("技能名 %q 含非法字符（只允许字母、数字、空格、. _ -）", name)
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("技能名不能包含 ..")
	}
	// 兜底：显式拒绝路径分隔符与盘符（namePattern 已经不允许，
	// 但这里保留一条独立断言，避免将来放宽正则时静默漏掉穿越检查）。
	if strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("技能名不能包含路径分隔符: %q", name)
	}
	if len(name) >= 2 && name[1] == ':' {
		return fmt.Errorf("技能名不能包含盘符: %q", name)
	}
	return nil
}

// slugify 把技能名转成目录名：保留字母数字，其余折叠为单个连字符。
func slugify(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = fmt.Sprintf("skill-%d", time.Now().UnixNano())
	}
	return out
}

// sanitizeCategory 清洗分类目录名，禁止路径穿越。
func sanitizeCategory(category string) string {
	category = strings.Trim(strings.ReplaceAll(strings.TrimSpace(category), "\\", "/"), "/")
	if category == "" || category == "." {
		return ""
	}
	parts := strings.Split(category, "/")
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || part == "." || part == ".." {
			continue
		}
		if strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") {
			continue
		}
		clean = append(clean, slugify(part))
	}
	return strings.Join(clean, "/")
}

// writeSkillFile 把 frontmatter 与正文写到 dir/SKILL.md。
//
// 写入是**原子**的：先写同目录下的唯一临时文件，落盘后再 rename 覆盖目标，
// 所以中途失败不会留下半截的 SKILL.md（读到的永远是上一个完整版本）。
func writeSkillFile(dir string, raw map[string]any, body string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建技能目录失败: %w", err)
	}
	content := RenderSkillFile(raw, body)
	path := filepath.Join(dir, "SKILL.md")
	if err := writeFileAtomic(path, []byte(content), 0o644); err != nil {
		return fmt.Errorf("写入技能文件失败: %w", err)
	}
	return nil
}

// writeFileAtomic 把 data 原子地写入 path。
//
// 做法：先在**同一目录**下创建唯一临时文件（避免并发写互相覆盖同一个
// 固定名字的 .tmp），写完并 fsync 后再 rename 覆盖目标文件。
// rename 在同一文件系统内是原子的，读者要么看到旧内容、要么看到新内容，
// 不会读到半截文件。失败时临时文件会被清理。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	// 失败路径下清掉临时文件；成功后 rename 已把文件移走，这里是无害的空操作。
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	// rename 在 Windows 上可能因扫描器短暂持有读句柄而失败，做有界重试。
	return renameWithRetry(tmpName, path)
}

// ensureUnderRoot 校验 target 位于 root 之内（防路径穿越）。
//
// 用于所有由“用户输入的技能名/分类”拼出来的目录：
// 即便名字校验将来被放宽，也不可能写到技能根目录外面去。
func ensureUnderRoot(root, target string) error {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("解析技能根目录失败: %w", err)
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("解析技能路径失败: %w", err)
	}
	if targetAbs == rootAbs {
		return fmt.Errorf("拒绝访问技能根目录本身: %s", targetAbs)
	}
	if !strings.HasPrefix(targetAbs, rootAbs+string(os.PathSeparator)) {
		return fmt.Errorf("拒绝访问技能根目录外的路径: %s", targetAbs)
	}
	return nil
}

// normalizeDescription 把描述压成单行并限制长度（Hermes 的 60 字索引限制放宽到 200）。
func normalizeDescription(desc string) string {
	desc = strings.Join(strings.Fields(desc), " ")
	if desc == "" {
		return "（无描述）"
	}
	if len([]rune(desc)) > 200 {
		desc = string([]rune(desc)[:200])
	}
	return desc
}

// clipDescription 按字符截断描述。
func clipDescription(desc string, limit int) string {
	runes := []rune(strings.TrimSpace(desc))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit-3]) + "..."
}

// normalizeList 去空去重（保持顺序）。
func normalizeList(items []string) []string {
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		key := strings.ToLower(item)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, item)
	}
	return out
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// cloneMap 浅拷贝 frontmatter 映射。
func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
