package runtime

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// ComponentTypeKind 是组件协议类型，取值与 Python 版 ComponentTypes 枚举一致。
type ComponentTypeKind string

// 组件协议类型常量。
const (
	KindAction         ComponentTypeKind = "ACTION"
	KindCommand        ComponentTypeKind = "COMMAND"
	KindTool           ComponentTypeKind = "TOOL"
	KindEventHandler   ComponentTypeKind = "EVENT_HANDLER"
	KindHookHandler    ComponentTypeKind = "HOOK_HANDLER"
	KindMessageGateway ComponentTypeKind = "MESSAGE_GATEWAY"
	KindHomeCard       ComponentTypeKind = "HOME_CARD"
	KindReplyExtension ComponentTypeKind = "REPLY_EXTENSION"
)

// NormalizeComponentType 规范化组件类型字符串；不合法时返回空串。
func NormalizeComponentType(raw string) ComponentTypeKind {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "ACTION":
		return KindAction
	case "COMMAND":
		return KindCommand
	case "TOOL":
		return KindTool
	case "EVENT_HANDLER":
		return KindEventHandler
	case "HOOK_HANDLER":
		return KindHookHandler
	case "MESSAGE_GATEWAY":
		return KindMessageGateway
	case "HOME_CARD":
		return KindHomeCard
	case "REPLY_EXTENSION":
		return KindReplyExtension
	default:
		return ""
	}
}

// ComponentRegistrationError 表示组件声明不合法。
type ComponentRegistrationError struct {
	ComponentName string
	ComponentType string
	PluginID      string
	Reason        string
}

// Error 实现 error 接口。
func (e *ComponentRegistrationError) Error() string {
	return fmt.Sprintf("组件注册失败 %s.%s (%s): %s", e.PluginID, e.ComponentName, e.ComponentType, e.Reason)
}

// ComponentEntry 是组件注册中心的一条组件条目。
type ComponentEntry struct {
	Name           string
	FullName       string // plugin_id.name
	ComponentType  ComponentTypeKind
	PluginID       string
	Metadata       map[string]any
	Enabled        bool
	TimeoutMS      int
	ChatScope      string // all / group / private
	AllowedSession map[string]bool

	// Command 专用字段。
	Aliases         []string
	CompiledPattern *regexp.Regexp

	// Tool 专用字段。
	Platforms     map[string]bool
	Description   string
	ParametersRaw map[string]any
	InvokeMethod  string
	LegacyType    string

	// EventHandler 专用字段。
	EventType        string
	Weight           int
	InterceptMessage bool

	// HookHandler 专用字段。
	Hook        string
	Mode        string // blocking / observe
	Order       string // early / normal / late
	ErrorPolicy string // skip / abort

	// MessageGateway 专用字段。
	Platform  string
	RouteType string
}

// IsBlocking 判断 Hook 处理器是否为阻塞型。
func (e *ComponentEntry) IsBlocking() bool { return e.Mode == "" || e.Mode == "blocking" }

// IsObserve 判断 Hook 处理器是否为观察型。
func (e *ComponentEntry) IsObserve() bool { return e.Mode == "observe" }

// IsLegacyAction 判断 Tool 条目是否由旧 Action 组件转换而来。
func (e *ComponentEntry) IsLegacyAction() bool { return e.LegacyType == string(KindAction) }

func metaString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func metaInt(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}

func metaBool(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

// normalizeChatScope 规范化组件聊天类型适用范围。
func normalizeChatScope(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "group":
		return "group"
	case "private":
		return "private"
	default:
		return "all"
	}
}

// normalizePlatforms 校验 Tool / 回复扩展的平台声明，返回小写集合。
func normalizePlatforms(raw any, componentName string) (map[string]bool, error) {
	var items []string
	switch v := raw.(type) {
	case nil:
		items = nil
	case string:
		if strings.TrimSpace(v) != "" {
			items = []string{v}
		}
	case []string:
		items = v
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s platforms 必须是非空平台名称字符串或字符串列表；省略、None 或 [] 表示不限平台", componentName)
			}
			items = append(items, s)
		}
	default:
		return nil, fmt.Errorf("%s platforms 必须是非空平台名称字符串或字符串列表；省略、None 或 [] 表示不限平台", componentName)
	}
	out := map[string]bool{}
	for _, item := range items {
		s := strings.TrimSpace(item)
		if s == "" {
			return nil, fmt.Errorf("%s platforms 必须是非空平台名称字符串或字符串列表；省略、None 或 [] 表示不限平台", componentName)
		}
		out[strings.ToLower(s)] = true
	}
	return out, nil
}

// BuildComponentEntry 根据声明构造组件条目并校验。
func BuildComponentEntry(name string, componentType string, pluginID string, metadata map[string]any, chatScope string, allowedSession []string) (*ComponentEntry, error) {
	if metadata == nil {
		metadata = map[string]any{}
	}
	kind := NormalizeComponentType(componentType)
	if kind == "" {
		return nil, &ComponentRegistrationError{ComponentName: name, ComponentType: componentType, PluginID: pluginID, Reason: "组件类型 " + componentType + " 不存在"}
	}
	if strings.TrimSpace(name) == "" {
		return nil, &ComponentRegistrationError{ComponentName: name, ComponentType: componentType, PluginID: pluginID, Reason: "组件名称不能为空"}
	}

	entry := &ComponentEntry{
		Name:           name,
		FullName:       pluginID + "." + name,
		ComponentType:  kind,
		PluginID:       pluginID,
		Metadata:       metadata,
		Enabled:        true,
		TimeoutMS:      NormalizeComponentTimeoutMS(metaInt(metadata, "timeout_ms")),
		ChatScope:      normalizeChatScope(chatScope),
		AllowedSession: map[string]bool{},
	}
	if rawEnabled, ok := metadata["enabled"]; ok {
		if b, ok := rawEnabled.(bool); ok {
			entry.Enabled = b
		}
	}
	for _, s := range allowedSession {
		if s = strings.TrimSpace(s); s != "" {
			entry.AllowedSession[s] = true
		}
	}

	switch kind {
	case KindCommand:
		if rawAliases, ok := metadata["aliases"].([]any); ok {
			for _, a := range rawAliases {
				if s, ok := a.(string); ok {
					entry.Aliases = append(entry.Aliases, s)
				}
			}
		}
		if pattern := metaString(metadata, "command_pattern"); pattern != "" {
			compiled, err := regexp.Compile(pattern)
			if err != nil {
				// 与 Python 版一致：编译失败仅告警（写入日志），不阻断注册。
				entry.CompiledPattern = nil
			} else {
				entry.CompiledPattern = compiled
			}
		}
	case KindTool, KindAction:
		platforms, err := normalizePlatforms(metadata["platforms"], "Tool")
		if err != nil {
			return nil, &ComponentRegistrationError{ComponentName: name, ComponentType: componentType, PluginID: pluginID, Reason: err.Error()}
		}
		entry.Platforms = platforms
		desc := metaString(metadata, "description")
		if desc == "" {
			desc = metaString(metadata, "brief_description")
		}
		if desc == "" {
			desc = "工具 " + name
		}
		entry.Description = strings.TrimSpace(desc)
		if rawParams, ok := metadata["parameters_raw"].(map[string]any); ok {
			entry.ParametersRaw = rawParams
		} else if rawParams, ok := metadata["parameters_raw"].([]any); ok {
			// 列表形式参数声明转换为 properties 视图。
			props := map[string]any{}
			for _, p := range rawParams {
				if pm, ok := p.(map[string]any); ok {
					if pname, ok := pm["name"].(string); ok {
						props[pname] = pm
					}
				}
			}
			entry.ParametersRaw = map[string]any{"type": "object", "properties": props}
		}
		entry.InvokeMethod = metaString(metadata, "invoke_method")
		if entry.InvokeMethod == "" {
			entry.InvokeMethod = "plugin.invoke_tool"
		}
		entry.LegacyType = metaString(metadata, "legacy_component_type")
	case KindEventHandler:
		entry.EventType = metaString(metadata, "event_type")
		entry.Weight = metaInt(metadata, "weight")
		entry.InterceptMessage = metaBool(metadata, "intercept_message")
	case KindHookHandler:
		entry.Hook = strings.TrimSpace(metaString(metadata, "hook"))
		if entry.Hook == "" {
			return nil, &ComponentRegistrationError{ComponentName: name, ComponentType: componentType, PluginID: pluginID, Reason: "hook_handler 必须声明 hook 名称"}
		}
		entry.Mode = strings.ToLower(strings.TrimSpace(metaString(metadata, "mode")))
		if entry.Mode == "" {
			entry.Mode = "blocking"
		}
		if entry.Mode != "blocking" && entry.Mode != "observe" {
			return nil, &ComponentRegistrationError{ComponentName: name, ComponentType: componentType, PluginID: pluginID, Reason: "hook mode 必须是 blocking 或 observe: " + entry.Mode}
		}
		entry.Order = strings.ToLower(strings.TrimSpace(metaString(metadata, "order")))
		if entry.Order == "" {
			entry.Order = "normal"
		}
		if entry.Order != "early" && entry.Order != "normal" && entry.Order != "late" {
			return nil, &ComponentRegistrationError{ComponentName: name, ComponentType: componentType, PluginID: pluginID, Reason: "hook order 必须是 early/normal/late: " + entry.Order}
		}
		entry.ErrorPolicy = strings.ToLower(strings.TrimSpace(metaString(metadata, "error_policy")))
		if entry.ErrorPolicy == "" {
			entry.ErrorPolicy = "skip"
		}
		if entry.ErrorPolicy != "skip" && entry.ErrorPolicy != "abort" {
			return nil, &ComponentRegistrationError{ComponentName: name, ComponentType: componentType, PluginID: pluginID, Reason: "hook error_policy 必须是 skip 或 abort: " + entry.ErrorPolicy}
		}
	case KindMessageGateway:
		entry.Platform = metaString(metadata, "platform")
		entry.RouteType = strings.ToLower(strings.TrimSpace(metaString(metadata, "route_type")))
	}
	return entry, nil
}

// ComponentRegistry 是 Host 侧组件注册中心。
// 对应 Python 版 host/component_registry.py。
type ComponentRegistry struct {
	mu         sync.RWMutex
	components map[string]*ComponentEntry // full_name -> entry
	byType     map[ComponentTypeKind]map[string]*ComponentEntry
	byPlugin   map[string][]*ComponentEntry
}

// NewComponentRegistry 创建组件注册中心。
func NewComponentRegistry() *ComponentRegistry {
	return &ComponentRegistry{
		components: map[string]*ComponentEntry{},
		byType:     map[ComponentTypeKind]map[string]*ComponentEntry{},
		byPlugin:   map[string][]*ComponentEntry{},
	}
}

// RegisterComponent 注册单个组件。
func (r *ComponentRegistry) RegisterComponent(name, componentType, pluginID string, metadata map[string]any, chatScope string, allowedSession []string) error {
	entry, err := BuildComponentEntry(name, componentType, pluginID, metadata, chatScope, allowedSession)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addComponentLocked(entry)
	return nil
}

// RegisterPluginComponents 批量替换一个插件的组件集合；
// 全部校验通过后才替换，避免插件进入半注册状态。
func (r *ComponentRegistry) RegisterPluginComponents(pluginID string, components []map[string]any) (int, error) {
	prepared := make([]*ComponentEntry, 0, len(components))
	for _, data := range components {
		metadata, _ := data["metadata"].(map[string]any)
		if metadata == nil {
			metadata = map[string]any{}
		}
		chatScope, _ := data["chat_scope"].(string)
		if chatScope == "" {
			if cs, ok := metadata["chat_scope"].(string); ok {
				chatScope = cs
			}
		}
		var allowed []string
		switch raw := data["allowed_session"].(type) {
		case []any:
			for _, item := range raw {
				if s, ok := item.(string); ok {
					allowed = append(allowed, s)
				}
			}
		case []string:
			allowed = raw
		}
		name, _ := data["name"].(string)
		ct, _ := data["component_type"].(string)
		entry, err := BuildComponentEntry(name, ct, pluginID, metadata, chatScope, allowed)
		if err != nil {
			return 0, err
		}
		prepared = append(prepared, entry)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeComponentsByPluginLocked(pluginID)
	for _, entry := range prepared {
		r.addComponentLocked(entry)
	}
	return len(prepared), nil
}

// RemoveComponentsByPlugin 移除某个插件的所有组件，返回移除数量。
func (r *ComponentRegistry) RemoveComponentsByPlugin(pluginID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.removeComponentsByPluginLocked(pluginID)
}

func (r *ComponentRegistry) removeComponentsByPluginLocked(pluginID string) int {
	comps := r.byPlugin[pluginID]
	for _, comp := range comps {
		delete(r.components, comp.FullName)
		if typeDict := r.byType[comp.ComponentType]; typeDict != nil {
			delete(typeDict, comp.FullName)
		}
	}
	delete(r.byPlugin, pluginID)
	return len(comps)
}

func (r *ComponentRegistry) addComponentLocked(entry *ComponentEntry) {
	if old, ok := r.components[entry.FullName]; ok {
		// 同名旧组件覆盖。
		oldList := r.byPlugin[old.PluginID]
		for i, c := range oldList {
			if c.FullName == old.FullName {
				r.byPlugin[old.PluginID] = append(oldList[:i], oldList[i+1:]...)
				break
			}
		}
		if typeDict := r.byType[old.ComponentType]; typeDict != nil {
			delete(typeDict, old.FullName)
		}
	}
	r.components[entry.FullName] = entry
	if r.byType[entry.ComponentType] == nil {
		r.byType[entry.ComponentType] = map[string]*ComponentEntry{}
	}
	r.byType[entry.ComponentType][entry.FullName] = entry
	r.byPlugin[entry.PluginID] = append(r.byPlugin[entry.PluginID], entry)
}

// CheckComponentEnabled 判断组件在给定上下文是否可用。
func (r *ComponentRegistry) CheckComponentEnabled(component *ComponentEntry, sessionID string, isGroupChat *bool, groupID, platform string) bool {
	// 有平台上下文时过滤 Tool 和回复扩展的适用平台。
	if component.Platforms != nil && len(component.Platforms) > 0 && platform != "" {
		if !component.Platforms[strings.ToLower(strings.TrimSpace(platform))] {
			return false
		}
	}
	if sessionID != "" && component.AllowedSession != nil && component.AllowedSession["!disabled:"+sessionID] {
		return false
	}
	if isGroupChat != nil {
		if component.ChatScope == "group" && !*isGroupChat {
			return false
		}
		if component.ChatScope == "private" && *isGroupChat {
			return false
		}
	}
	if len(component.AllowedSession) > 0 {
		candidates := map[string]bool{}
		if sessionID != "" {
			candidates[sessionID] = true
		}
		if groupID != "" {
			candidates[groupID] = true
			if platform != "" {
				candidates[platform+":"+groupID] = true
			}
		}
		matched := false
		for c := range candidates {
			if component.AllowedSession[c] {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return component.Enabled
}

// ToggleComponentStatus 启用或禁用指定组件；sessionID 非空时仅对该会话生效。
func (r *ComponentRegistry) ToggleComponentStatus(fullName string, enabled bool, sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	comp, ok := r.components[fullName]
	if !ok {
		return false
	}
	if sessionID != "" {
		key := "!disabled:" + sessionID
		if enabled {
			delete(comp.AllowedSession, key)
		} else {
			comp.AllowedSession[key] = true
		}
	} else {
		comp.Enabled = enabled
	}
	return true
}

// TogglePluginStatus 批量启用或禁用某插件的所有组件，返回处理的组件数量。
func (r *ComponentRegistry) TogglePluginStatus(pluginID string, enabled bool, sessionID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	comps := r.byPlugin[pluginID]
	for _, comp := range comps {
		if sessionID != "" {
			key := "!disabled:" + sessionID
			if enabled {
				delete(comp.AllowedSession, key)
			} else {
				comp.AllowedSession[key] = true
			}
		} else {
			comp.Enabled = enabled
		}
	}
	return len(comps)
}

// GetComponent 按全名查询组件。
func (r *ComponentRegistry) GetComponent(fullName string) (*ComponentEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.components[fullName]
	return c, ok
}

// GetComponentsByType 按类型查询组件。
// ACTION 类型返回由旧 Action 转换而来的 TOOL 条目（与 Python 版语义一致）。
func (r *ComponentRegistry) GetComponentsByType(componentType string, enabledOnly bool, sessionID string, isGroupChat *bool, groupID, platform string) []*ComponentEntry {
	kind := NormalizeComponentType(componentType)
	r.mu.RLock()
	defer r.mu.RUnlock()

	if kind == KindAction {
		out := []*ComponentEntry{}
		for _, c := range r.byType[KindTool] {
			if c.IsLegacyAction() && (!enabledOnly || r.CheckComponentEnabled(c, sessionID, isGroupChat, groupID, platform)) {
				out = append(out, c)
			}
		}
		sortEntries(out)
		return out
	}
	out := []*ComponentEntry{}
	for _, c := range r.byType[kind] {
		if !enabledOnly || r.CheckComponentEnabled(c, sessionID, isGroupChat, groupID, platform) {
			out = append(out, c)
		}
	}
	sortEntries(out)
	return out
}

// GetComponentsByPlugin 按插件查询组件。
func (r *ComponentRegistry) GetComponentsByPlugin(pluginID string, enabledOnly bool, sessionID string) []*ComponentEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	comps := r.byPlugin[pluginID]
	out := make([]*ComponentEntry, 0, len(comps))
	for _, c := range comps {
		if !enabledOnly || r.CheckComponentEnabled(c, sessionID, nil, "", "") {
			out = append(out, c)
		}
	}
	sortEntries(out)
	return out
}

// CommandMatch 是 find_command_by_text 的匹配结果。
type CommandMatch struct {
	Entry  *ComponentEntry
	Groups map[string]any
}

// FindCommandByText 通过文本匹配命令正则，返回组件与命名捕获组。
func (r *ComponentRegistry) FindCommandByText(text, sessionID string) *CommandMatch {
	r.mu.RLock()
	defer r.mu.RUnlock()
	commands := make([]*ComponentEntry, 0, len(r.byType[KindCommand]))
	for _, c := range r.byType[KindCommand] {
		commands = append(commands, c)
	}
	sortEntries(commands)
	for _, comp := range commands {
		if !r.CheckComponentEnabled(comp, sessionID, nil, "", "") {
			continue
		}
		if comp.CompiledPattern != nil {
			if m := comp.CompiledPattern.FindStringSubmatch(text); m != nil {
				groups := map[string]any{}
				for i, name := range comp.CompiledPattern.SubexpNames() {
					if i == 0 || name == "" {
						continue
					}
					if i < len(m) {
						groups[name] = m[i]
					}
				}
				return &CommandMatch{Entry: comp, Groups: groups}
			}
		}
		for _, alias := range comp.Aliases {
			if strings.HasPrefix(text, alias) {
				return &CommandMatch{Entry: comp, Groups: map[string]any{}}
			}
		}
	}
	return nil
}

// GetEventHandlers 查询指定事件类型的处理器，按 weight 降序排序。
func (r *ComponentRegistry) GetEventHandlers(eventType string, enabledOnly bool, sessionID string) []*ComponentEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := []*ComponentEntry{}
	for _, c := range r.byType[KindEventHandler] {
		if (!enabledOnly || r.CheckComponentEnabled(c, sessionID, nil, "", "")) && c.EventType == eventType {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Weight > out[j].Weight })
	return out
}

// GetHookHandlers 获取订阅指定命名 Hook 的全部处理器，
// 按 (mode, order, plugin_id, name) 排序。
func (r *ComponentRegistry) GetHookHandlers(hookName string, enabledOnly bool, sessionID string) []*ComponentEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := []*ComponentEntry{}
	for _, c := range r.byType[KindHookHandler] {
		if (!enabledOnly || r.CheckComponentEnabled(c, sessionID, nil, "", "")) && c.Hook == hookName {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := hookModeRank(out[i].Mode), hookModeRank(out[j].Mode)
		if ri != rj {
			return ri < rj
		}
		oi, oj := hookOrderRank(out[i].Order), hookOrderRank(out[j].Order)
		if oi != oj {
			return oi < oj
		}
		if out[i].PluginID != out[j].PluginID {
			return out[i].PluginID < out[j].PluginID
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func hookModeRank(mode string) int {
	if mode == "blocking" {
		return 0
	}
	if mode == "observe" {
		return 1
	}
	return 99
}

func hookOrderRank(order string) int {
	switch order {
	case "early":
		return 0
	case "normal":
		return 1
	case "late":
		return 2
	default:
		return 99
	}
}

// GetTools 查询所有工具组件。
func (r *ComponentRegistry) GetTools(enabledOnly bool, sessionID string) []*ComponentEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := []*ComponentEntry{}
	for _, c := range r.byType[KindTool] {
		if (!enabledOnly || r.CheckComponentEnabled(c, sessionID, nil, "", "")) && !c.IsLegacyAction() {
			out = append(out, c)
		}
	}
	sortEntries(out)
	return out
}

// GetStats 返回注册统计。
func (r *ComponentRegistry) GetStats() map[string]int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	stats := map[string]int{"total": len(r.components)}
	for kind, m := range r.byType {
		key := strings.ToLower(string(kind))
		stats[key] = len(m)
	}
	stats["plugins"] = len(r.byPlugin)
	return stats
}

func sortEntries(entries []*ComponentEntry) {
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].FullName < entries[j].FullName })
}
