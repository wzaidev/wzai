package runtime

import (
	"sort"
	"sync"
)

// NormalizeComponentTimeoutMS 规范化组件超时毫秒数；负值归零。
// 对应 Python 版 host/component_timeout.py。
func NormalizeComponentTimeoutMS(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

// HookSpec 是命名 Hook 的静态规格定义。
// 对应 Python 版 host/hook_spec_registry.py 的 HookSpec。
type HookSpec struct {
	Name                string
	Description         string
	ParametersSchema    map[string]any
	DefaultTimeoutMS    int
	AllowBlocking       bool
	AllowObserve        bool
	AllowAbort          bool
	AllowKwargsMutation bool
}

// HookSpecRegistry 是命名 Hook 规格注册中心。
type HookSpecRegistry struct {
	mu    sync.RWMutex
	specs map[string]HookSpec
}

// NewHookSpecRegistry 创建 Hook 规格注册中心。
func NewHookSpecRegistry() *HookSpecRegistry {
	return &HookSpecRegistry{specs: map[string]HookSpec{}}
}

// ErrEmptyHookName 表示 Hook 名称为空。
type ErrEmptyHookName struct{}

// Error 实现 error 接口。
func (ErrEmptyHookName) Error() string { return "Hook 名称不能为空" }

// ErrBadHookSchema 表示 Hook 参数模型不合法。
type ErrBadHookSchema struct{}

// Error 实现 error 接口。
func (ErrBadHookSchema) Error() string { return "Hook 参数模型必须是 object 类型" }

// NormalizeHookName 规范化 Hook 名称；为空时报错。
func NormalizeHookName(hookName string) (string, error) {
	normalized := trimSpace(hookName)
	if normalized == "" {
		return "", ErrEmptyHookName{}
	}
	return normalized, nil
}

// NormalizeParametersSchema 规范化 Hook 参数模型为对象级 JSON Schema。
func NormalizeParametersSchema(rawSchema map[string]any) (map[string]any, error) {
	if len(rawSchema) == 0 {
		return map[string]any{}, nil
	}
	out := deepCopyMap(rawSchema)
	t, _ := out["type"].(string)
	_, hasProps := out["properties"]
	if t != "" && t != "object" && !hasProps {
		return nil, ErrBadHookSchema{}
	}
	if (t == "" || t == "object") && !hasProps {
		// 顶层是属性映射时包装为对象级 Schema。
		return map[string]any{"type": "object", "properties": out}, nil
	}
	if t == "" {
		out["type"] = "object"
	}
	if out["type"] != "object" {
		return nil, ErrBadHookSchema{}
	}
	return out, nil
}

// NormalizeSpec 规范化 Hook 规格副本。
func NormalizeSpec(spec HookSpec) (HookSpec, error) {
	name, err := NormalizeHookName(spec.Name)
	if err != nil {
		return HookSpec{}, err
	}
	schema, err := NormalizeParametersSchema(spec.ParametersSchema)
	if err != nil {
		return HookSpec{}, err
	}
	if spec.DefaultTimeoutMS < 0 {
		spec.DefaultTimeoutMS = 0
	}
	return HookSpec{
		Name:                name,
		Description:         trimSpace(spec.Description),
		ParametersSchema:    schema,
		DefaultTimeoutMS:    spec.DefaultTimeoutMS,
		AllowBlocking:       spec.AllowBlocking,
		AllowObserve:        spec.AllowObserve,
		AllowAbort:          spec.AllowAbort,
		AllowKwargsMutation: spec.AllowKwargsMutation,
	}, nil
}

// RegisterHookSpec 注册单个 Hook 规格，返回规范化后的规格。
func (r *HookSpecRegistry) RegisterHookSpec(spec HookSpec) (HookSpec, error) {
	normalized, err := NormalizeSpec(spec)
	if err != nil {
		return HookSpec{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.specs[normalized.Name] = normalized
	return normalized, nil
}

// RegisterHookSpecs 批量注册 Hook 规格。
func (r *HookSpecRegistry) RegisterHookSpecs(specs []HookSpec) ([]HookSpec, error) {
	out := make([]HookSpec, 0, len(specs))
	for _, spec := range specs {
		n, err := r.RegisterHookSpec(spec)
		if err != nil {
			return out, err
		}
		out = append(out, n)
	}
	return out, nil
}

// UnregisterHookSpec 注销指定 Hook 规格。
func (r *HookSpecRegistry) UnregisterHookSpec(hookName string) bool {
	name, err := NormalizeHookName(hookName)
	if err != nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.specs[name]
	delete(r.specs, name)
	return ok
}

// GetHookSpec 获取指定 Hook 的规格副本；未注册时返回 false。
func (r *HookSpecRegistry) GetHookSpec(hookName string) (HookSpec, bool) {
	name, err := NormalizeHookName(hookName)
	if err != nil {
		return HookSpec{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec, ok := r.specs[name]
	if !ok {
		return HookSpec{}, false
	}
	n, err := NormalizeSpec(spec)
	if err != nil {
		return HookSpec{}, false
	}
	return n, true
}

// ListHookSpecs 返回按名称升序排列的全部规格。
func (r *HookSpecRegistry) ListHookSpecs() []HookSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]HookSpec, 0, len(r.specs))
	for _, spec := range r.specs {
		n, err := NormalizeSpec(spec)
		if err != nil {
			continue
		}
		out = append(out, n)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Clear 清空全部 Hook 规格。
func (r *HookSpecRegistry) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.specs = map[string]HookSpec{}
}

// RegisterBuiltinChatHookSpecs 是 chat 模块内置 Hook 规格注册器
// （对应 Python 版 register_chat_hook_specs 的 Go 侧锚点；其余模块同形）。
func RegisterBuiltinChatHookSpecs(registry *HookSpecRegistry) []HookSpec {
	specs := []HookSpec{
		{
			Name:        "chat.command.before_execute",
			Description: "命令执行前触发；可修改 matched_groups 或中止命令。",
			ParametersSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message":        map[string]any{"type": "object", "description": "会话消息字典"},
					"command_name":   map[string]any{"type": "string"},
					"plugin_id":      map[string]any{"type": "string"},
					"matched_groups": map[string]any{"type": "object"},
				},
				"required": []string{"message", "command_name", "plugin_id"},
			},
			AllowBlocking:       true,
			AllowObserve:        true,
			AllowAbort:          true,
			AllowKwargsMutation: true,
		},
		{
			Name:        "chat.command.after_execute",
			Description: "命令执行后触发；可修改执行结果。",
			ParametersSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message":                 map[string]any{"type": "object"},
					"command_name":            map[string]any{"type": "string"},
					"plugin_id":               map[string]any{"type": "string"},
					"matched_groups":          map[string]any{"type": "object"},
					"success":                 map[string]any{"type": "boolean"},
					"response":                map[string]any{"type": "string"},
					"intercept_message_level": map[string]any{"type": "integer"},
					"continue_process":        map[string]any{"type": "boolean"},
				},
				"required": []string{"message", "command_name", "plugin_id"},
			},
			AllowBlocking:       true,
			AllowObserve:        true,
			AllowAbort:          true,
			AllowKwargsMutation: true,
		},
		{
			Name:        "chat.message.pre_process",
			Description: "消息预处理阶段触发；可修改消息内容。",
			ParametersSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message": map[string]any{"type": "object"},
				},
				"required": []string{"message"},
			},
			AllowBlocking:       true,
			AllowObserve:        true,
			AllowAbort:          true,
			AllowKwargsMutation: true,
		},
	}
	registered, _ := registry.RegisterHookSpecs(specs)
	return registered
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && isSpaceByte(s[start]) {
		start++
	}
	for end > start && isSpaceByte(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}
