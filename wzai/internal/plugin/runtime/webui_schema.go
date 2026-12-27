// Package runtime 插件 WebUI 协议。
//
// 对应 Python 版 plugin_runtime/webui_schema.py：
// 定义简单组件页面（declarative）与隔离 HTML 页面（custom）的声明结构、
// 引用完整性校验与体积限制。
package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// WebUI 协议常量，与 Python 版一致。
const (
	// MaxDeclarationBytes 是 webui.json 声明上限（128 KiB）。
	MaxDeclarationBytes = 131072
	// MaxCustomDocumentBytes 是单个自定义页面 HTML 上限（2 MiB）。
	MaxCustomDocumentBytes = 2 * 1024 * 1024
	// MaxDocumentsBytes 是自定义页面产物总量上限（8 MiB）。
	MaxDocumentsBytes = 8 * 1024 * 1024
	// MaxRegistrationBytes 是注册元数据上限（512 KiB）。
	MaxRegistrationBytes = 524288
	// MaxArgumentBytes 是单次调用参数上限（64 KiB）。
	MaxArgumentBytes = 65536
)

// WebUICapabilities 是 WebUI 协议能力列表。
var WebUICapabilities = []string{"declarative_basic", "custom_pages", "image_upload", "structured_arguments"}

var (
	webuiIdentifierPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,63}$`)
	webuiAPIPattern        = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,127}$`)
	webuiFieldPattern      = regexp.MustCompile(`^(?:[a-zA-Z0-9_-]+(?:\.[a-zA-Z0-9_-]+)*)?$`)
)

// ValidateJSON 限制 JSON 的深度、元素数及 UTF-8 总量，拒绝非 JSON 值而不隐式转换。
func ValidateJSON(value any, maxBytes, maxDepth int) error {
	if maxBytes <= 0 {
		maxBytes = MaxArgumentBytes
	}
	if maxDepth <= 0 {
		maxDepth = 12
	}
	type node struct {
		value any
		depth int
	}
	pending := []node{{value, 0}}
	count := 0
	for len(pending) > 0 {
		n := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		count++
		if n.depth > maxDepth || count > 20000 {
			return fmt.Errorf("JSON 超过 %d 层或 20000 个元素", maxDepth)
		}
		switch v := n.value.(type) {
		case map[string]any:
			if count+len(pending)+len(v) > 20000 {
				return fmt.Errorf("JSON 超过 20000 个元素")
			}
			for k, child := range v {
				_ = k
				pending = append(pending, node{child, n.depth + 1})
			}
		case []any:
			if count+len(pending)+len(v) > 20000 {
				return fmt.Errorf("JSON 超过 20000 个元素")
			}
			for _, child := range v {
				pending = append(pending, node{child, n.depth + 1})
			}
		case nil, string, bool, float64, int, int64:
			// 合法 JSON 标量。
		default:
			return fmt.Errorf("仅接受 JSON 数据")
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("JSON 序列化失败: %w", err)
	}
	if len(raw) > maxBytes {
		return fmt.Errorf("JSON 超过 %d KiB", maxBytes/1024)
	}
	return nil
}

// WebUINode 是页面组件节点。
type WebUINode struct {
	Type     string           `json:"type"`
	Label    string           `json:"label,omitempty"`
	Name     string           `json:"name,omitempty"`
	Value    any              `json:"value,omitempty"`
	Action   string           `json:"action,omitempty"`
	Variant  string           `json:"variant,omitempty"`
	Format   string           `json:"format,omitempty"`
	Columns  any              `json:"columns,omitempty"`
	Options  []map[string]any `json:"options,omitempty"`
	Children []WebUINode      `json:"children,omitempty"`
	Extra    map[string]any   `json:"-"`
}

// WebUIPage 是页面声明。mode 决定 declarative / custom。
type WebUIPage struct {
	ID           string                    `json:"id"`
	Title        string                    `json:"title"`
	Description  string                    `json:"description,omitempty"`
	Placement    string                    `json:"placement,omitempty"`
	Icon         string                    `json:"icon,omitempty"`
	Mode         string                    `json:"mode"`
	Queries      map[string]map[string]any `json:"queries,omitempty"`
	Actions      map[string]map[string]any `json:"actions,omitempty"`
	Uploads      map[string]map[string]any `json:"uploads,omitempty"`
	Content      []WebUINode               `json:"content,omitempty"`
	AutoRefresh  bool                      `json:"auto_refresh,omitempty"`
	PollInterval int                       `json:"poll_interval_seconds,omitempty"`
	Entry        string                    `json:"entry,omitempty"`
	Layout       string                    `json:"layout,omitempty"`
	Document     string                    `json:"document,omitempty"`
}

// DocumentRevision 返回自定义页面 HTML 的 SHA256 摘要。
func (p *WebUIPage) DocumentRevision() string {
	sum := sha256.Sum256([]byte(p.Document))
	return hex.EncodeToString(sum[:])
}

// WebUIExtension 是插件注册的完整 WebUI 扩展声明。
type WebUIExtension struct {
	SchemaVersion        int         `json:"schema_version"`
	RequiredCapabilities []string    `json:"required_capabilities,omitempty"`
	WorkspaceTitle       string      `json:"workspace_title,omitempty"`
	Pages                []WebUIPage `json:"pages"`
}

// LoadWebUIExtension 在插件目录读取 webui.json 声明；文件不存在时返回 (nil, nil)。
// 对应 Python 版 load_webui_extension（含符号链接与路径逃逸防护）。
func LoadWebUIExtension(pluginDir string) (*WebUIExtension, error) {
	root, err := filepath.Abs(pluginDir)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, "webui.json")
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("webui.json 必须位于插件目录内，且不能是符号链接")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, MaxDeclarationBytes+1)
	n, _ := f.Read(buf)
	if n > MaxDeclarationBytes {
		return nil, fmt.Errorf("webui.json 超过 128 KiB")
	}
	raw := buf[:n]

	var declaration map[string]any
	if err := json.Unmarshal(raw, &declaration); err != nil {
		return nil, fmt.Errorf("webui.json 解析失败: %w", err)
	}

	// 展开 custom 页面的 entry 文件为 document 字段。
	if pages, ok := declaration["pages"].([]any); ok {
		if len(pages) > 20 {
			return nil, fmt.Errorf("每插件最多 20 个页面")
		}
		totalDocBytes := 0
		for _, p := range pages {
			page, ok := p.(map[string]any)
			if !ok || page["mode"] != "custom" {
				continue
			}
			entry, _ := page["entry"].(string)
			if entry == "" || len(entry) > 200 {
				return nil, fmt.Errorf("custom 页面必须通过 entry 读取 HTML，不能内联 document")
			}
			if _, inline := page["document"]; inline {
				return nil, fmt.Errorf("custom 页面必须通过 entry 读取 HTML，不能内联 document")
			}
			if !isSafeRelativeHTML(entry) {
				return nil, fmt.Errorf("entry 必须是插件内的相对 HTML 路径")
			}
			target := filepath.Join(root, filepath.FromSlash(entry))
			absTarget, err := filepath.Abs(target)
			if err != nil {
				return nil, err
			}
			rel, err := filepath.Rel(root, absTarget)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("entry 超出插件目录")
			}
			content, err := os.ReadFile(absTarget)
			if err != nil {
				return nil, fmt.Errorf("entry 必须是普通 HTML 文件: %w", err)
			}
			if len(content) > MaxCustomDocumentBytes {
				return nil, fmt.Errorf("自定义页面超过 2 MiB")
			}
			totalDocBytes += len(content)
			if totalDocBytes > MaxDocumentsBytes {
				return nil, fmt.Errorf("自定义页面总量超过 8 MiB")
			}
			page["document"] = string(content)
		}
	}

	stripped, err := json.Marshal(declaration)
	if err != nil {
		return nil, err
	}
	var ext WebUIExtension
	if err := json.Unmarshal(stripped, &ext); err != nil {
		return nil, fmt.Errorf("webui.json 结构不合法: %w", err)
	}
	if err := ValidateWebUIExtension(&ext); err != nil {
		return nil, err
	}
	return &ext, nil
}

// isSafeRelativeHTML 判断 entry 是否为安全的相对 HTML 路径。
func isSafeRelativeHTML(entry string) bool {
	if filepath.IsAbs(entry) || strings.Contains(entry, "\x00") {
		return false
	}
	clean := filepath.ToSlash(entry)
	if strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") {
		return false
	}
	return strings.EqualFold(filepath.Ext(entry), ".html")
}

// ValidateWebUIExtension 校验 WebUI 扩展声明（对应 WebUIExtension 的两个 model_validator）。
func ValidateWebUIExtension(ext *WebUIExtension) error {
	if ext.SchemaVersion == 0 {
		ext.SchemaVersion = 2
	}
	if ext.SchemaVersion != 2 {
		return fmt.Errorf("WebUI 协议已升级为 2；请按 docs/plugin-webui.md 迁移声明")
	}
	if len(ext.Pages) < 1 {
		return fmt.Errorf("至少需要声明 1 个页面")
	}
	if len(ext.Pages) > 20 {
		return fmt.Errorf("每插件最多 20 个页面")
	}
	caps := map[string]bool{}
	for _, c := range ext.RequiredCapabilities {
		caps[c] = true
	}
	pageIDs := map[string]bool{}
	hasWorkspace := false
	totalDoc := 0
	for i := range ext.Pages {
		page := &ext.Pages[i]
		if page.Mode == "" {
			page.Mode = "declarative"
		}
		if page.ID == "" || !webuiIdentifierPattern.MatchString(page.ID) {
			return fmt.Errorf("页面 ID 不合法: %q", page.ID)
		}
		if pageIDs[page.ID] {
			return fmt.Errorf("页面 ID 重复: %s", page.ID)
		}
		pageIDs[page.ID] = true
		if page.Title == "" || len(page.Title) > 80 {
			return fmt.Errorf("页面 %s 的 title 长度必须在 1 到 80 之间", page.ID)
		}
		if page.Placement == "workspace" {
			hasWorkspace = true
		}
		// 参数类型检查。
		structured := false
		for _, binding := range appendBindings(page.Queries, page.Actions) {
			if params, ok := binding["parameters"].(map[string]any); ok {
				for _, raw := range params {
					if pm, ok := raw.(map[string]any); ok {
						t, _ := pm["type"].(string)
						if t == "array" || t == "object" {
							structured = true
						}
					}
				}
			}
		}
		if structured && !caps["structured_arguments"] {
			return fmt.Errorf("结构化参数需要声明 required_capabilities: structured_arguments")
		}

		switch page.Mode {
		case "declarative":
			if page.PollInterval == 1 || page.PollInterval == 2 {
				return fmt.Errorf("轮询间隔至少3秒；0表示关闭")
			}
			if err := validateDeclarativePage(page); err != nil {
				return err
			}
		case "custom":
			if !caps["custom_pages"] {
				return fmt.Errorf("custom 页面需要声明 required_capabilities: custom_pages")
			}
			if len(page.Uploads) > 0 && !caps["image_upload"] {
				return fmt.Errorf("图片上传需要声明 required_capabilities: image_upload")
			}
			if page.Document == "" || len(page.Document) > MaxCustomDocumentBytes {
				return fmt.Errorf("自定义页面必须非空且不超过 2 MiB")
			}
			for _, q := range page.Queries {
				if _, ok := q["confirmation"]; ok && q["confirmation"] != nil {
					return fmt.Errorf("queries 不声明 confirmation")
				}
			}
			totalDoc += len(page.Document)
			if totalDoc > MaxDocumentsBytes {
				return fmt.Errorf("自定义页面产物总量超过 8 MiB")
			}
		default:
			return fmt.Errorf("页面 mode 必须是 declarative 或 custom: %s", page.Mode)
		}
	}
	if hasWorkspace && ext.WorkspaceTitle == "" {
		return fmt.Errorf("顶部工作区必须声明 workspace_title")
	}
	return nil
}

func appendBindings(a, b map[string]map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(a)+len(b))
	for _, v := range a {
		out = append(out, v)
	}
	for _, v := range b {
		out = append(out, v)
	}
	return out
}

// validateDeclarativePage 校验声明式页面的引用完整性。
func validateDeclarativePage(page *WebUIPage) error {
	if len(page.Content) == 0 {
		return fmt.Errorf("声明式页面 content 不能为空")
	}
	inputs := map[string]bool{}
	dialogs := map[string]bool{}

	var walk func(nodes []WebUINode, depth int) error
	walk = func(nodes []WebUINode, depth int) error {
		if depth > 8 {
			return fmt.Errorf("页面超过 8 层")
		}
		if len(nodes) > 200 {
			return fmt.Errorf("页面超过 200 个组件")
		}
		for _, node := range nodes {
			if node.Type == "" {
				return fmt.Errorf("组件缺少 type")
			}
			switch node.Type {
			case "dialog":
				if depth != 1 || dialogs[node.Name] {
					return fmt.Errorf("dialog 必须位于 content 顶层且名称唯一")
				}
				dialogs[node.Name] = true
				fallthrough
			case "stack", "card", "grid", "tabs", "collapsible":
				if err := walk(node.Children, depth+1); err != nil {
					return err
				}
			case "input", "date", "select", "switch", "pagination":
				if node.Name == "" {
					return fmt.Errorf("交互组件必须声明 name")
				}
				if inputs[node.Name] {
					return fmt.Errorf("重复输入字段: %s", node.Name)
				}
				inputs[node.Name] = true
			case "button":
				if node.Action == "" {
					return fmt.Errorf("button 必须声明 action")
				}
				if _, ok := page.Actions[node.Action]; !ok {
					return fmt.Errorf("未声明的操作: %s", node.Action)
				}
				if node.Variant == "danger" {
					action := page.Actions[node.Action]
					if action["confirmation"] == nil {
						return fmt.Errorf("danger 操作必须声明 confirmation")
					}
				}
			case "text", "stat", "progress", "image", "table", "chart":
				// 纯展示组件无需额外校验。
			default:
				return fmt.Errorf("未知组件类型: %s", node.Type)
			}
		}
		return nil
	}
	if err := walk(page.Content, 1); err != nil {
		return err
	}
	for _, q := range page.Queries {
		if len(q) > 0 {
			if _, hasArgs := q["arguments"]; hasArgs {
				return fmt.Errorf("queries 只接受表单参数，不声明 arguments 或 confirmation")
			}
			if _, hasConfirm := q["confirmation"]; hasConfirm {
				return fmt.Errorf("queries 只接受表单参数，不声明 arguments 或 confirmation")
			}
		}
	}
	return nil
}

// ReplaceWebUIDocuments 校验并替换自定义页面 HTML（热重载）。
// payload 结构为 {"documents": [{"id","entry","document"}]}。
func ReplaceWebUIDocuments(ext *WebUIExtension, payload map[string]any) (*WebUIExtension, error) {
	rawDocs, _ := payload["documents"].([]any)
	if len(rawDocs) > 20 {
		return nil, fmt.Errorf("documents 最多 20 项")
	}
	docs := map[string]string{}
	for _, rd := range rawDocs {
		m, ok := rd.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("documents 项必须是字典")
		}
		id, _ := m["id"].(string)
		entry, _ := m["entry"].(string)
		document, _ := m["document"].(string)
		if id == "" || entry == "" || document == "" {
			return nil, fmt.Errorf("documents 项必须包含 id/entry/document")
		}
		key := id + "\x00" + entry
		if _, dup := docs[key]; dup {
			return nil, fmt.Errorf("页面声明已改变或重复，请重载插件")
		}
		docs[key] = document
	}
	expected := map[string]bool{}
	for _, page := range ext.Pages {
		if page.Mode == "custom" {
			expected[page.ID+"\x00"+page.Entry] = true
		}
	}
	if len(docs) != len(expected) {
		return nil, fmt.Errorf("页面声明已改变或重复，请重载插件")
	}
	for key := range docs {
		if !expected[key] {
			return nil, fmt.Errorf("页面声明已改变或重复，请重载插件")
		}
	}

	clone := *ext
	clone.Pages = append([]WebUIPage{}, ext.Pages...)
	for i := range clone.Pages {
		if clone.Pages[i].Mode != "custom" {
			continue
		}
		key := clone.Pages[i].ID + "\x00" + clone.Pages[i].Entry
		clone.Pages[i].Document = docs[key]
	}
	if err := ValidateWebUIExtension(&clone); err != nil {
		return nil, err
	}
	return &clone, nil
}

// ValidateParameterValue 严格检查嵌套参数；对象只接受已声明属性，数字不接受布尔值。
// schema 为 webui 参数声明（type/required/max_length/minimum/maximum/choices/items/properties/max_items）。
func ValidateParameterValue(parameter map[string]any, value any) bool {
	pType, _ := parameter["type"].(string)
	switch pType {
	case "array":
		list, ok := value.([]any)
		if !ok {
			return false
		}
		maxItems := 1000
		if v, ok := parameter["max_items"].(float64); ok {
			maxItems = int(v)
		}
		if len(list) > maxItems {
			return false
		}
		items, _ := parameter["items"].(map[string]any)
		if items == nil {
			return false
		}
		for _, item := range list {
			if !ValidateParameterValue(items, item) {
				return false
			}
		}
		return true
	case "object":
		m, ok := value.(map[string]any)
		if !ok {
			return false
		}
		props, _ := parameter["properties"].(map[string]any)
		for k := range m {
			if _, declared := props[k]; !declared {
				return false
			}
		}
		for name, raw := range props {
			prop, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			required, _ := prop["required"].(bool)
			if v, exists := m[name]; exists {
				if !ValidateParameterValue(prop, v) {
					return false
				}
			} else if required {
				return false
			}
		}
		return true
	case "string":
		s, ok := value.(string)
		if !ok {
			return false
		}
		if maxLength, ok := parameter["max_length"].(float64); ok && len([]rune(s)) > int(maxLength) {
			return false
		}
	case "integer":
		f, ok := value.(float64)
		if !ok || math.Trunc(f) != f {
			return false
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return false
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return false
		}
	default:
		return false
	}
	// choices 限制（标量类型）。
	if choices, ok := parameter["choices"].([]any); ok && len(choices) > 0 {
		found := false
		for _, c := range choices {
			if c == value {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	// 数值范围。
	if f, ok := value.(float64); ok {
		if minV, ok := parameter["minimum"].(float64); ok && f < minV {
			return false
		}
		if maxV, ok := parameter["maximum"].(float64); ok && f > maxV {
			return false
		}
	}
	return true
}
