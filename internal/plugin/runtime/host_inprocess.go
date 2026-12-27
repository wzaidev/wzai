package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
)

// InProcessPlugin 是编译进主程序的插件在进程内实现的接口。
//
// Go 版不再支持动态加载 Python 插件，编译期注册的 Go 插件通过该接口
// 对应 Python 版 SDK 的 BasePlugin 生命周期：
//
//	OnLoad / OnEnable / OnDisable / OnUnload
type InProcessPlugin interface {
	// Manifest 返回插件的静态声明（等价于 _manifest.json）。
	Manifest() *PluginManifest
	// OnLoad 在插件被加载时调用一次。
	OnLoad(ctx context.Context, api PluginAPI) error
	// OnEnable 在插件被启用时调用。
	OnEnable(ctx context.Context) error
	// OnDisable 在插件被禁用时调用。
	OnDisable(ctx context.Context) error
	// OnUnload 在插件被卸载时调用一次。
	OnUnload(ctx context.Context) error
}

// PluginAPI 是插件在进程内可用的宿主能力集合（对应 SDK 的 PluginContext）。
type PluginAPI interface {
	// RegisterComponent 注册一个组件（action/command/tool/event_handler/hook_handler）。
	RegisterComponent(name, componentType string, metadata map[string]any) error
	// UnregisterComponent 注销组件。
	UnregisterComponent(name string) error
	// PluginID 返回插件 ID。
	PluginID() string
	// DataDir 返回插件持久数据目录。
	DataDir() string
	// RuntimeDir 返回插件运行时目录。
	RuntimeDir() string
	// EmitLog 记录插件日志。
	EmitLog(level, message string)
}

// InProcessHost 管理编译进主程序的插件（In-Process Host）。
//
// 与 SubprocessHost 并列：内置 Go 插件在宿主进程内直接执行，
// 组件同样注册到 ComponentRegistry，供事件桥、Hook 分发与工具查询使用。
type InProcessHost struct {
	mu       sync.RWMutex
	group    string
	root     string
	registry *ComponentRegistry
	plugins  map[string]*inProcessEntry
	order    []string
	log      *logger.Logger
}

type inProcessEntry struct {
	plugin    InProcessPlugin
	manifest  *PluginManifest
	loaded    bool
	enabled   bool
	paths     *PluginPaths
	toolCalls map[string]int // full_name -> 调用次数
}

// NewInProcessHost 创建进程内插件宿主。
func NewInProcessHost(projectRoot string) *InProcessHost {
	return &InProcessHost{
		group:    GroupBuiltin,
		registry: NewComponentRegistry(),
		plugins:  map[string]*inProcessEntry{},
		log:      logger.Get("plugin_runtime.inproc"),
		root:     projectRoot,
	}
}

// GroupName 返回分组名。
func (h *InProcessHost) GroupName() string { return h.group }

// Registry 返回组件注册中心。
func (h *InProcessHost) Registry() *ComponentRegistry { return h.registry }

// Register 编译期注册插件实例。
func (h *InProcessHost) Register(plugin InProcessPlugin) error {
	manifest := plugin.Manifest()
	if manifest == nil {
		return fmt.Errorf("InProcessPlugin.Manifest() 不能为 nil")
	}
	if _, errs, _ := ParseManifest(manifestToRaw(manifest), "", "", true); len(errs) > 0 {
		return fmt.Errorf("插件 %s manifest 校验失败: %s", manifest.ID, strings.Join(errs, "; "))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.plugins[manifest.ID]; ok {
		return fmt.Errorf("插件重复注册: %s", manifest.ID)
	}
	paths, err := BuildPluginPaths(manifest.ID, h.root)
	if err != nil {
		return fmt.Errorf("插件 %s 路径分配失败: %w", manifest.ID, err)
	}
	h.plugins[manifest.ID] = &inProcessEntry{plugin: plugin, manifest: manifest, paths: paths, toolCalls: map[string]int{}}
	h.order = append(h.order, manifest.ID)
	return nil
}

func manifestToRaw(m *PluginManifest) map[string]any {
	// ParseManifest 接受原始字典；这里经 JSON 往返把全部已类型化字段透传。
	// 注意：ParseManifest 的静态校验要求 description/license/author/urls/
	// host_application/sdk/i18n 齐备，若只透传部分字段，任何插件都无法注册。
	data, err := json.Marshal(m)
	if err != nil {
		// 序列化失败时退回最小字段集（与旧实现一致）。
		return map[string]any{
			"manifest_version": m.ManifestVersion,
			"id":               m.ID,
			"name":             m.Name,
			"version":          m.Version,
		}
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return map[string]any{
			"manifest_version": m.ManifestVersion,
			"id":               m.ID,
			"name":             m.Name,
			"version":          m.Version,
		}
	}
	return raw
}

// LoadPlugin 加载单个插件（对应 lifecycle load）。
func (h *InProcessHost) LoadPlugin(ctx context.Context, pluginID string) error {
	h.mu.Lock()
	entry, ok := h.plugins[pluginID]
	if !ok {
		h.mu.Unlock()
		return NewRPCError(CodePluginNotFound, "插件未注册: "+pluginID, nil)
	}
	if entry.loaded {
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()

	api := &inProcessAPI{host: h, pluginID: pluginID}
	if err := entry.plugin.OnLoad(ctx, api); err != nil {
		return fmt.Errorf("插件 %s OnLoad 失败: %w", pluginID, err)
	}
	h.mu.Lock()
	entry.loaded = true
	h.mu.Unlock()
	h.log.Infof("插件已加载: %s", pluginID)
	return nil
}

// EnablePlugin 启用插件（对应 lifecycle enable）。
func (h *InProcessHost) EnablePlugin(ctx context.Context, pluginID string) error {
	h.mu.Lock()
	entry, ok := h.plugins[pluginID]
	loaded := ok && entry.loaded
	h.mu.Unlock()
	if !ok {
		return NewRPCError(CodePluginNotFound, "插件未注册: "+pluginID, nil)
	}
	if !loaded {
		if err := h.LoadPlugin(ctx, pluginID); err != nil {
			return err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.plugins[pluginID].enabled {
		return nil
	}
	if err := h.plugins[pluginID].plugin.OnEnable(ctx); err != nil {
		return fmt.Errorf("插件 %s OnEnable 失败: %w", pluginID, err)
	}
	h.plugins[pluginID].enabled = true
	h.registry.TogglePluginStatus(pluginID, true, "")
	h.log.Infof("插件已启用: %s", pluginID)
	return nil
}

// DisablePlugin 禁用插件（对应 lifecycle disable）。
func (h *InProcessHost) DisablePlugin(ctx context.Context, pluginID string) error {
	h.mu.Lock()
	entry, ok := h.plugins[pluginID]
	if !ok {
		h.mu.Unlock()
		return NewRPCError(CodePluginNotFound, "插件未注册: "+pluginID, nil)
	}
	enabled := entry.enabled
	h.mu.Unlock()
	if !enabled {
		return nil
	}
	if err := entry.plugin.OnDisable(ctx); err != nil {
		return fmt.Errorf("插件 %s OnDisable 失败: %w", pluginID, err)
	}
	h.mu.Lock()
	entry.enabled = false
	h.mu.Unlock()
	h.registry.TogglePluginStatus(pluginID, false, "")
	h.log.Infof("插件已禁用: %s", pluginID)
	return nil
}

// UnloadPlugin 卸载插件（对应 lifecycle unload）。
func (h *InProcessHost) UnloadPlugin(ctx context.Context, pluginID string) error {
	if err := h.DisablePlugin(ctx, pluginID); err != nil {
		var nf *RPCError
		if asRPC(err, &nf) && nf.Code == CodePluginNotFound {
			return err
		}
	}
	h.mu.Lock()
	entry, ok := h.plugins[pluginID]
	if !ok {
		h.mu.Unlock()
		return NewRPCError(CodePluginNotFound, "插件未注册: "+pluginID, nil)
	}
	if !entry.loaded {
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()

	if err := entry.plugin.OnUnload(ctx); err != nil {
		return fmt.Errorf("插件 %s OnUnload 失败: %w", pluginID, err)
	}
	h.registry.RemoveComponentsByPlugin(pluginID)
	h.mu.Lock()
	entry.loaded = false
	h.mu.Unlock()
	h.log.Infof("插件已卸载: %s", pluginID)
	return nil
}

func asRPC(err error, target **RPCError) bool {
	if e, ok := err.(*RPCError); ok {
		*target = e
		return true
	}
	return false
}

// LoadedPlugins 返回已加载插件 ID（稳定顺序）。
func (h *InProcessHost) LoadedPlugins() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := []string{}
	for _, id := range h.order {
		if h.plugins[id].loaded {
			out = append(out, id)
		}
	}
	return out
}

// Snapshot 返回插件状态快照（WebUI 使用）。
func (h *InProcessHost) Snapshot() map[string]map[string]any {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := map[string]map[string]any{}
	for id, e := range h.plugins {
		out[id] = map[string]any{
			"loaded":     e.loaded,
			"enabled":    e.enabled,
			"version":    e.manifest.Version,
			"name":       e.manifest.Name,
			"data_dir":   e.paths.DataDir,
			"tool_calls": len(e.toolCalls),
		}
	}
	return out
}

// inProcessAPI 是 PluginAPI 的进程内实现。
type inProcessAPI struct {
	host     *InProcessHost
	pluginID string
}

// RegisterComponent 注册组件到宿主注册中心。
func (a *inProcessAPI) RegisterComponent(name, componentType string, metadata map[string]any) error {
	return a.host.registry.RegisterComponent(name, componentType, a.pluginID, metadata, "all", nil)
}

// UnregisterComponent 通过整组替换注销组件。
func (a *inProcessAPI) UnregisterComponent(name string) error {
	fullName := a.pluginID + "." + name
	a.host.registry.RemoveComponentsByPlugin(a.pluginID)
	_ = fullName
	return nil
}

// PluginID 返回插件 ID。
func (a *inProcessAPI) PluginID() string { return a.pluginID }

// DataDir 返回插件持久数据目录。
func (a *inProcessAPI) DataDir() string {
	a.host.mu.RLock()
	defer a.host.mu.RUnlock()
	if e, ok := a.host.plugins[a.pluginID]; ok {
		return e.paths.DataDir
	}
	return ""
}

// RuntimeDir 返回插件运行时目录。
func (a *inProcessAPI) RuntimeDir() string {
	a.host.mu.RLock()
	defer a.host.mu.RUnlock()
	if e, ok := a.host.plugins[a.pluginID]; ok {
		return e.paths.RuntimeDir
	}
	return ""
}

// EmitLog 记录插件日志。
func (a *inProcessAPI) EmitLog(level, message string) {
	a.host.log.Infof("[plugin:%s][%s] %s", a.pluginID, level, message)
}

// SupervisorGroup 导出 InProcessHost 作为 Hook 分发参与方。
func (h *InProcessHost) SupervisorGroup() SupervisorGroup {
	return SupervisorGroup{
		GroupName: h.group,
		Registry:  h.registry,
		Invoke: func(ctx context.Context, pluginID, componentName string, args map[string]any, timeoutMS int) (map[string]any, error) {
			return h.invokeComponent(ctx, pluginID, componentName, args)
		},
	}
}

// invokeComponent 在进程内直接执行组件逻辑：内置插件组件以注册时
// metadata["handler"] 提供的 Go 函数承载。
func (h *InProcessHost) invokeComponent(ctx context.Context, pluginID, componentName string, args map[string]any) (map[string]any, error) {
	entry, ok := h.registry.GetComponent(pluginID + "." + componentName)
	if !ok {
		return nil, NewRPCError(CodePluginNotFound, "组件不存在: "+pluginID+"."+componentName, nil)
	}
	if handler, ok := entry.Metadata["handler"].(func(ctx context.Context, args map[string]any) (map[string]any, error)); ok {
		return handler(ctx, args)
	}
	// 无 handler 的组件（仅声明型，如 command 元数据）返回空成功。
	return map[string]any{"success": true}, nil
}

// PluginIDs 按字典序返回全部已注册插件 ID。
func (h *InProcessHost) PluginIDs() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := append([]string{}, h.order...)
	sort.Strings(out)
	return out
}
