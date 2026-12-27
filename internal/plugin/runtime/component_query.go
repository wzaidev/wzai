// Package runtime 组件查询服务与权限校验。
//
// 对应 Python 版 plugin_runtime/component_query.py 与 core/local_operator.py：
// 把运行时组件注册中心转换为 ActionInfo / CommandInfo / ToolInfo，
// 并提供命令权限判定（config.PluginConfig）。
package runtime

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/config"
)

// BuildScopedUserID 构造插件管理权限使用的跨平台用户 ID。
// 与 Python 版一致：仅平台前缀转小写，user_id 保持原样（openid 大小写敏感）。
func BuildScopedUserID(platform, userID string) string {
	p := strings.ToLower(strings.TrimSpace(platform))
	u := strings.TrimSpace(userID)
	if p == "" || u == "" {
		return ""
	}
	return p + ":" + u
}

// NormalizeOperatorPermissions 规范化插件管理权限列表。
func NormalizeOperatorPermissions(permissionList []string) map[string]bool {
	out := map[string]bool{}
	for _, permission := range permissionList {
		permission = strings.TrimSpace(permission)
		if permission == "" {
			continue
		}
		platform, userID, found := strings.Cut(permission, ":")
		if !found {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(platform))+":"+strings.TrimSpace(userID)] = true
	}
	return out
}

// HasPluginManagementPermission 判断用户是否具有插件生命周期管理权限。
func HasPluginManagementPermission(platform, userID string, permissionList []string, localOperator, relayedByPlugin bool) bool {
	if relayedByPlugin {
		return false
	}
	if localOperator {
		return true
	}
	scoped := BuildScopedUserID(platform, userID)
	if scoped == "" {
		return false
	}
	return NormalizeOperatorPermissions(permissionList)[scoped]
}

// HasCommandPermission 判断用户或聊天是否被允许执行受保护命令。
func HasCommandPermission(commandID, platform, userID, sessionID string, operatorPermissions []string, commandPermissions map[string]config.CommandPermissionConfig, localOperator, relayedByPlugin bool) bool {
	if relayedByPlugin {
		return false
	}
	if HasPluginManagementPermission(platform, userID, operatorPermissions, localOperator, false) {
		return true
	}
	rule, ok := commandPermissions[commandID]
	if !ok {
		return false
	}
	allowedUsers := NormalizeOperatorPermissions(rule.AllowUsers)
	allowedChats := map[string]bool{}
	for _, chatID := range rule.AllowChats {
		if c := strings.TrimSpace(chatID); c != "" {
			allowedChats[c] = true
		}
	}
	scoped := BuildScopedUserID(platform, userID)
	return allowedUsers[scoped] || allowedChats[sessionID]
}

// IsCommandDisabled 判断命令是否在 plugin.disabled_commands 中停用。
func IsCommandDisabled(fullName string, disabledCommands []string) bool {
	for _, c := range disabledCommands {
		if strings.TrimSpace(c) == fullName {
			return true
		}
	}
	return false
}

// ActionActivationType 是动作激活类型。
type ActionActivationType string

// 动作激活类型常量，与 core 包一致。
const (
	ActivationNever   ActionActivationType = "never"
	ActivationAlways  ActionActivationType = "always"
	ActivationRandom  ActionActivationType = "random"
	ActivationKeyword ActionActivationType = "keyword"
)

// ActionInfo 描述一个可被 Planner 选中的动作。
type ActionInfo struct {
	Name                        string
	Description                 string
	Enabled                     bool
	PluginName                  string
	ActionParameters            map[string]string
	ActionRequire               []string
	AssociatedTypes             []string
	ActivationType              ActionActivationType
	RandomActivationProbability float64
	ActivationKeywords          []string
	KeywordCaseSensitive        bool
	ParallelAction              bool
}

// CommandInfo 描述一个命令组件。
type CommandInfo struct {
	Name        string
	Description string
	Enabled     bool
	PluginName  string
	Permission  string
	Aliases     []string
}

// ToolInfo 描述一个可被 LLM 调用的工具。
type ToolInfo struct {
	Name        string
	Description string
	Enabled     bool
	PluginName  string
	Parameters  map[string]any
}

// LLMDefinition 生成供 LLM 使用的规范化工具定义。
func (t ToolInfo) LLMDefinition() map[string]any {
	def := map[string]any{"name": t.Name, "description": t.Description}
	if t.Parameters != nil {
		def["parameters"] = t.Parameters
	}
	return def
}

// ComponentQueryService 是插件组件查询服务。
type ComponentQueryService struct {
	mu     sync.RWMutex
	groups []SupervisorGroup
	// 权限配置读取器；返回全局 plugin 配置。为 nil 时使用宽松默认（全部允许）。
	pluginConfig func() config.PluginConfig
}

// NewComponentQueryService 创建组件查询服务。
func NewComponentQueryService(groups []SupervisorGroup, pluginConfig func() config.PluginConfig) *ComponentQueryService {
	return &ComponentQueryService{groups: groups, pluginConfig: pluginConfig}
}

// SetGroups 更新组件来源。
func (s *ComponentQueryService) SetGroups(groups []SupervisorGroup) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groups = groups
}

func (s *ComponentQueryService) currentGroups() []SupervisorGroup {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]SupervisorGroup{}, s.groups...)
}

// GetActions 返回全部动作信息（按名称排序）。
func (s *ComponentQueryService) GetActions() map[string]ActionInfo {
	out := map[string]ActionInfo{}
	for _, group := range s.currentGroups() {
		for _, entry := range group.Registry.GetComponentsByType(string(KindAction), true, "", nil, "", "") {
			out[entry.FullName] = BuildActionInfo(entry)
		}
	}
	return out
}

// BuildActionInfo 把 ActionEntry 转为 ActionInfo。
// 对应 Python 版 ComponentQueryService._build_action_info。
func BuildActionInfo(entry *ComponentEntry) ActionInfo {
	info := ActionInfo{
		Name:           entry.FullName,
		Description:    entry.Description,
		Enabled:        entry.Enabled,
		PluginName:     entry.PluginID,
		ActivationType: ActivationKeyword,
	}
	if raw, ok := entry.Metadata["action_parameters"].(map[string]any); ok {
		info.ActionParameters = map[string]string{}
		for k, v := range raw {
			info.ActionParameters[k] = fmt.Sprint(v)
		}
	}
	info.ActionRequire = stringListFrom(entry.Metadata["action_require"])
	info.AssociatedTypes = stringListFrom(entry.Metadata["associated_types"])
	info.ActivationKeywords = stringListFrom(entry.Metadata["activation_keywords"])
	if v, ok := entry.Metadata["activation_type"].(string); ok && v != "" {
		info.ActivationType = CoerceActivationType(v)
	}
	if v, ok := entry.Metadata["random_activation_probability"].(float64); ok {
		info.RandomActivationProbability = v
	}
	info.KeywordCaseSensitive = metaBool(entry.Metadata, "keyword_case_sensitive")
	info.ParallelAction = metaBool(entry.Metadata, "parallel_action")
	return info
}

// CoerceActivationType 把任意取值规范化为动作激活类型。
func CoerceActivationType(raw string) ActionActivationType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "never":
		return ActivationNever
	case "always":
		return ActivationAlways
	case "random":
		return ActivationRandom
	case "keyword":
		return ActivationKeyword
	default:
		return ActivationKeyword
	}
}

// GetAction 按名称查询动作。
func (s *ComponentQueryService) GetAction(name string) (ActionInfo, bool) {
	for _, group := range s.currentGroups() {
		if entry, ok := group.Registry.GetComponent(name); ok && entry.IsLegacyAction() {
			return BuildActionInfo(entry), true
		}
	}
	return ActionInfo{}, false
}

// GetCommands 返回全部命令信息。
func (s *ComponentQueryService) GetCommands() map[string]CommandInfo {
	out := map[string]CommandInfo{}
	for _, group := range s.currentGroups() {
		for _, entry := range group.Registry.GetComponentsByType(string(KindCommand), true, "", nil, "", "") {
			out[entry.FullName] = BuildCommandInfo(entry)
		}
	}
	return out
}

// BuildCommandInfo 把 CommandEntry 转为 CommandInfo。
func BuildCommandInfo(entry *ComponentEntry) CommandInfo {
	permission := metaString(entry.Metadata, "permission")
	return CommandInfo{
		Name:        entry.Name,
		Description: metaString(entry.Metadata, "description"),
		Enabled:     entry.Enabled,
		PluginName:  entry.PluginID,
		Permission:  permission,
		Aliases:     append([]string{}, entry.Aliases...),
	}
}

// FindCommand 按文本查找命令，返回 (CommandInfo, 命名捕获组, 是否命中)。
// 命中后按 plugin.permission / command_permissions 做权限校验；
// 权限不足时返回 ok=true 但 allowed=false（调用方据此回复拦截提示）。
func (s *ComponentQueryService) FindCommand(text, sessionID string) (info CommandInfo, groups map[string]any, matched bool) {
	for _, group := range s.currentGroups() {
		if m := group.Registry.FindCommandByText(text, sessionID); m != nil {
			return BuildCommandInfo(m.Entry), m.Groups, true
		}
	}
	return CommandInfo{}, nil, false
}

// CheckCommandPermission 校验命令权限，返回 (allowed, 是否静默拒绝)。
func (s *ComponentQueryService) CheckCommandPermission(info CommandInfo, platform, userID, sessionID string, localOperator bool) (bool, bool) {
	var cfg config.PluginConfig
	if s.pluginConfig != nil {
		cfg = s.pluginConfig()
	}
	fullName := info.PluginName + "." + info.Name
	if IsCommandDisabled(fullName, cfg.DisabledCommands) {
		return false, true
	}
	if info.Permission != "operator" {
		return true, false
	}
	allowed := HasCommandPermission(fullName, platform, userID, sessionID, cfg.Permission, cfg.CommandPermissions, localOperator, false)
	if !allowed {
		return false, cfg.SilentPermissionDenied
	}
	return true, false
}

// GetTools 返回全部工具信息。
func (s *ComponentQueryService) GetTools() map[string]ToolInfo {
	out := map[string]ToolInfo{}
	for _, group := range s.currentGroups() {
		for _, entry := range group.Registry.GetTools(true, "") {
			out[entry.FullName] = ToolInfo{
				Name:        entry.FullName,
				Description: entry.Description,
				Enabled:     entry.Enabled,
				PluginName:  entry.PluginID,
				Parameters:  ToolParametersSchema(entry),
			}
		}
	}
	return out
}

// GetTool 按名称查询工具。
func (s *ComponentQueryService) GetTool(name string) (ToolInfo, bool) {
	for _, group := range s.currentGroups() {
		if entry, ok := group.Registry.GetComponent(name); ok && entry.ComponentType == KindTool {
			return ToolInfo{
				Name: entry.FullName, Description: entry.Description, Enabled: entry.Enabled,
				PluginName: entry.PluginID, Parameters: ToolParametersSchema(entry),
			}, true
		}
	}
	return ToolInfo{}, false
}

// LLMToolDefinitions 返回可供 LLM 使用的工具定义（OpenAI function-calling 风格）。
func (s *ComponentQueryService) LLMToolDefinitions() []map[string]any {
	tools := s.GetTools()
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		out = append(out, tools[name].LLMDefinition())
	}
	return out
}

// ListHookSpecs 返回 Hook 规格（WebUI 使用）。
func (s *ComponentQueryService) ListHookSpecs(registry *HookSpecRegistry) []map[string]any {
	out := []map[string]any{}
	for _, spec := range registry.ListHookSpecs() {
		out = append(out, map[string]any{
			"name":                  spec.Name,
			"description":           spec.Description,
			"parameters_schema":     spec.ParametersSchema,
			"default_timeout_ms":    spec.DefaultTimeoutMS,
			"allow_blocking":        spec.AllowBlocking,
			"allow_observe":         spec.AllowObserve,
			"allow_abort":           spec.AllowAbort,
			"allow_kwargs_mutation": spec.AllowKwargsMutation,
		})
	}
	return out
}

func stringListFrom(raw any) []string {
	out := []string{}
	switch v := raw.(type) {
	case []string:
		out = append(out, v...)
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}
