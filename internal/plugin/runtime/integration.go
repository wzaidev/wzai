package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
)

// 插件生命周期状态常量，与 Python 版 get_plugin_load_statuses 的取值一致。
const (
	StatusNotLoaded = "not_loaded"
	StatusLoading   = "loading"
	StatusLoaded    = "loaded"
	StatusStopped   = "stopped"
	StatusBlocked   = "blocked"
	StatusFailed    = "failed"
)

// DependencySyncState 表示一次插件依赖同步后的状态。
type DependencySyncState struct {
	BlockedChangedPluginIDs []string
	EnvironmentChanged      bool
}

// AdapterRuntimeTransitionResult 是适配器离线或上线操作的结构化结果。
type AdapterRuntimeTransitionResult struct {
	Success          bool
	ChangedPluginIDs []string
	PendingPluginIDs []string
	FailedPlugins    map[string]string
}

// PluginStateFile 是插件启用状态的持久化结构。
type PluginStateFile struct {
	Version int                         `json:"version"`
	Plugins map[string]PluginStateEntry `json:"plugins"`
}

// PluginStateEntry 是单个插件的持久化状态。
type PluginStateEntry struct {
	Enabled     bool   `json:"enabled"`
	LastUpdated string `json:"last_updated"`
}

// PluginRuntimeManager 是插件运行时管理器（单例）。
//
// 对应 Python 版 integration.py 的 PluginRuntimeManager：
//   - 管理双 Host 的生命周期（内置插件 InProcessHost / 第三方插件 SubprocessHost）
//   - 将事件桥接到运行时的事件分发
//   - 触发跨 Host 的命名 Hook 调用
//   - 在组件注册中心中查找命令
//   - 提供统一的能力实现注册接口
type PluginRuntimeManager struct {
	mu sync.RWMutex

	inProcess  *InProcessHost
	subprocess *SubprocessHost
	registry   *ComponentRegistry
	hook       *HookDispatcher
	events     *EventBridge
	query      *ComponentQueryService

	statePath   string
	state       PluginStateFile
	statuses    map[string]string
	reasons     map[string]string // 加载失败原因
	usage       *PluginUsageTracker
	usageActive bool

	started      bool
	instanceRoot string
	cfgProvider  func() *config.Config

	log *logger.Logger
}

// NewPluginRuntimeManager 创建插件运行时管理器。
func NewPluginRuntimeManager(instanceRoot string) *PluginRuntimeManager {
	m := &PluginRuntimeManager{
		instanceRoot: instanceRoot,
		statuses:     map[string]string{},
		reasons:      map[string]string{},
		log:          logger.Get("plugin_runtime.integration"),
		statePath:    filepath.Join(instanceRoot, "data", "plugin_runtime", "plugin_state.json"),
	}
	m.registry = NewComponentRegistry()
	m.inProcess = NewInProcessHost(instanceRoot)
	// 组件查询同时使用进程内与子进程注册中心。
	groups := []SupervisorGroup{m.inProcess.SupervisorGroup()}
	m.query = NewComponentQueryService(groups, m.pluginConfig)
	m.hook = NewHookDispatcher(groups, NewHookSpecRegistry(), DefaultHookTimeoutMS(10))
	m.events = NewEventBridge(groups)
	return m
}

// SetConfigProvider 注入配置读取器（用于权限判定与运行时开关）。
func (m *PluginRuntimeManager) SetConfigProvider(fn func() *config.Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfgProvider = fn
}

func (m *PluginRuntimeManager) pluginConfig() config.PluginConfig {
	m.mu.RLock()
	fn := m.cfgProvider
	m.mu.RUnlock()
	if fn == nil {
		return config.PluginConfig{}
	}
	cfg := fn()
	if cfg == nil {
		return config.PluginConfig{}
	}
	return cfg.Plugin
}

// InProcessHost 返回进程内插件宿主。
func (m *PluginRuntimeManager) InProcessHost() *InProcessHost { return m.inProcess }

// SubprocessHost 返回子进程插件监督器；未配置时返回 nil。
func (m *PluginRuntimeManager) SubprocessHost() *SubprocessHost {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.subprocess
}

// Registry 返回统一的组件注册中心（进程内插件）。
func (m *PluginRuntimeManager) Registry() *ComponentRegistry { return m.registry }

// HookDispatcher 返回命名 Hook 分发器。
func (m *PluginRuntimeManager) HookDispatcher() *HookDispatcher { return m.hook }

// EventBridge 返回事件桥。
func (m *PluginRuntimeManager) EventBridge() *EventBridge { return m.events }

// Query 返回组件查询服务。
func (m *PluginRuntimeManager) Query() *ComponentQueryService { return m.query }

// ToolProvider 返回工具 Provider 视图。
func (m *PluginRuntimeManager) ToolProvider() *ToolProviderSource {
	return &ToolProviderSource{Groups: m.groups()}
}

// InvokeComponent 调用某个插件注册的组件（命令 / 工具 / 动作）。
//
// 对应 Python：plugin_runtime 中 host 侧 call_component 的统一入口。
// 命令组件的调用方（聊天流水线）只需要 pluginID + 组件短名与参数。
func (m *PluginRuntimeManager) InvokeComponent(ctx context.Context, pluginID, componentName string, args map[string]any, timeoutMS int) (map[string]any, error) {
	for _, group := range m.groups() {
		if _, ok := group.Registry.GetComponent(pluginID + "." + componentName); !ok {
			continue
		}
		if group.Invoke == nil {
			return nil, NewRPCError(CodeCapabilityDenied, "插件组没有调用入口: "+group.GroupName, nil)
		}
		return group.Invoke(ctx, pluginID, componentName, args, timeoutMS)
	}
	return nil, NewRPCError(CodePluginNotFound, fmt.Sprintf("组件不存在: %s.%s", pluginID, componentName), nil)
}

func (m *PluginRuntimeManager) groups() []SupervisorGroup {
	m.mu.RLock()
	defer m.mu.RUnlock()
	groups := []SupervisorGroup{m.inProcess.SupervisorGroup()}
	if m.subprocess != nil {
		groups = append(groups, SupervisorGroup{
			GroupName: m.subprocess.GroupName(),
			Registry:  m.subprocess.Registry(),
			Invoke:    m.subprocess.InvokePlugin,
		})
	}
	return groups
}

// refreshGroups 把当前 Host 组合回写事件桥与 Hook 分发器。
func (m *PluginRuntimeManager) refreshGroups() {
	groups := m.groups()
	m.events.groups = groups
	m.hook.mu.Lock()
	m.hook.groups = groups
	m.hook.mu.Unlock()
	m.query.SetGroups(groups)
}

// AttachSubprocessHost 绑定第三方插件子进程监督器。
func (m *PluginRuntimeManager) AttachSubprocessHost(host *SubprocessHost) {
	m.mu.Lock()
	m.subprocess = host
	m.mu.Unlock()
	m.refreshGroups()
}

// RegisterHookSpecs 注册内置 Hook 规格（对应 register_builtin_hook_specs）。
func (m *PluginRuntimeManager) RegisterHookSpecs(specs ...HookSpec) error {
	return m.hook.RegisterHookSpecs(specs)
}

// LoadState 读取插件启用状态文件。
func (m *PluginRuntimeManager) LoadState() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(m.statePath), 0o755); err != nil {
		return fmt.Errorf("创建插件状态目录失败: %w", err)
	}
	raw, err := os.ReadFile(m.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			m.state = PluginStateFile{Version: 1, Plugins: map[string]PluginStateEntry{}}
			return nil
		}
		return fmt.Errorf("读取插件状态失败: %w", err)
	}
	var state PluginStateFile
	if err := json.Unmarshal(raw, &state); err != nil {
		return fmt.Errorf("插件状态文件格式错误: %w", err)
	}
	if state.Version != 1 || state.Plugins == nil {
		return fmt.Errorf("插件状态文件格式错误（version 必须为 1）: %s", m.statePath)
	}
	m.state = state
	return nil
}

// SaveState 原子写入插件启用状态文件。
func (m *PluginRuntimeManager) SaveState() error {
	m.mu.Lock()
	state := m.state
	m.mu.Unlock()
	state.Version = 1
	if state.Plugins == nil {
		state.Plugins = map[string]PluginStateEntry{}
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(m.statePath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(m.statePath), "plugin_state.*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, m.statePath); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// IsPluginEnabled 返回插件是否按持久化状态启用（默认启用）。
func (m *PluginRuntimeManager) IsPluginEnabled(pluginID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if entry, ok := m.state.Plugins[pluginID]; ok {
		return entry.Enabled
	}
	return true
}

// SetPluginEnabled 设置插件启用状态并持久化。
func (m *PluginRuntimeManager) SetPluginEnabled(pluginID string, enabled bool) error {
	m.mu.Lock()
	if m.state.Plugins == nil {
		m.state.Plugins = map[string]PluginStateEntry{}
	}
	m.state.Plugins[pluginID] = PluginStateEntry{
		Enabled:     enabled,
		LastUpdated: time.Now().UTC().Format(time.RFC3339),
	}
	m.mu.Unlock()
	return m.SaveState()
}

// DiscoverPlugins 扫描 data/plugins 目录并返回已发现的插件（含禁用项）。
func (m *PluginRuntimeManager) DiscoverPlugins(hostVersion, sdkVersion string, forceCompat bool) []DiscoveredPlugin {
	return IteratePluginManifests(
		[]string{filepath.Join(m.instanceRoot, "data", "plugins")},
		true, false, forceCompat, hostVersion, sdkVersion,
	)
}

// LoadAll 加载并启用全部持久化状态为启用的进程内插件。
func (m *PluginRuntimeManager) LoadAll(ctx context.Context) error {
	m.mu.Lock()
	m.started = true
	m.mu.Unlock()

	ids := m.inProcess.PluginIDs()
	var errs []string
	for _, id := range ids {
		if !m.IsPluginEnabled(id) {
			m.setStatus(id, StatusNotLoaded)
			continue
		}
		m.setStatus(id, StatusLoading)
		if err := m.inProcess.LoadPlugin(ctx, id); err != nil {
			m.setStatus(id, StatusFailed)
			m.setReason(id, err.Error())
			errs = append(errs, err.Error())
			continue
		}
		if err := m.inProcess.EnablePlugin(ctx, id); err != nil {
			m.setStatus(id, StatusFailed)
			m.setReason(id, err.Error())
			errs = append(errs, err.Error())
			continue
		}
		m.setStatus(id, StatusLoaded)
	}

	// 启动第三方插件子进程。
	m.mu.RLock()
	sub := m.subprocess
	m.mu.RUnlock()
	if sub != nil {
		m.setStatus(sub.GroupName(), StatusLoading)
		if err := sub.Start(ctx); err != nil {
			m.setStatus(sub.GroupName(), StatusFailed)
			m.setReason(sub.GroupName(), err.Error())
			errs = append(errs, err.Error())
		} else {
			m.setStatus(sub.GroupName(), StatusLoaded)
		}
	}
	m.refreshGroups()

	// 把本管理器设为**进程级的插件工具来源** ✓。
	//
	// 这样宿主（maisaka）不必持有插件运行时的引用，就能拿到插件工具 ——
	// 插件工具因此可以进入 deferred 目录（tool_search → tool_call）✓。
	// 解析器而不是快照：插件随时可能装载/卸载，来源要保持"活的" ✓。
	SetActiveToolProviderResolver(func() *ToolProviderSource { return m.ToolProvider() })

	// 启动使用时长跟踪。
	m.startUsageTracking()

	if len(errs) > 0 {
		return fmt.Errorf("部分插件加载失败: %s", strings.Join(errs, "; "))
	}
	return nil
}

func (m *PluginRuntimeManager) startUsageTracking() {
	path := filepath.Join(m.instanceRoot, "data", "plugin_runtime", "plugin_usage.json")
	tracker := NewPluginUsageTracker(path)
	if err := tracker.Load(); err != nil {
		m.log.Warnf("插件使用时长记录加载失败: %v", err)
		return
	}
	m.mu.Lock()
	m.usage = tracker
	m.usageActive = true
	m.mu.Unlock()
	m.reconcileUsage()
}

func (m *PluginRuntimeManager) reconcileUsage() {
	m.mu.RLock()
	tracker := m.usage
	active := m.usageActive
	m.mu.RUnlock()
	if tracker == nil || !active {
		return
	}
	ids := m.inProcess.LoadedPlugins()
	tracker.Reconcile(ids)
}

// PluginUsageSeconds 返回插件累计使用时长快照。
func (m *PluginRuntimeManager) PluginUsageSeconds() map[string]float64 {
	m.reconcileUsage()
	m.mu.RLock()
	tracker := m.usage
	m.mu.RUnlock()
	if tracker == nil {
		return map[string]float64{}
	}
	return tracker.Snapshot()
}

// StopAll 停止全部插件与子进程，并保存使用时长。
func (m *PluginRuntimeManager) StopAll(ctx context.Context) error {
	m.mu.Lock()
	m.usageActive = false
	tracker := m.usage
	sub := m.subprocess
	m.started = false
	m.mu.Unlock()

	for _, id := range m.inProcess.PluginIDs() {
		if err := m.inProcess.UnloadPlugin(ctx, id); err != nil {
			m.log.Warnf("卸载插件 %s 失败: %v", id, err)
		}
		m.setStatus(id, StatusStopped)
	}
	// 插件都停了 ⇒ 进程级工具来源不再有效（否则会指向已卸载的插件）✓。
	SetActiveToolProviderResolver(nil)
	if sub != nil {
		sub.Shutdown(ctx, "shutdown")
	}
	m.hook.WaitObserve()
	if tracker != nil {
		if err := tracker.Save(); err != nil {
			m.log.Errorf("保存插件使用时长失败: %v", err)
		}
	}
	return nil
}

// EnablePlugin 启用插件（lifecycle enable + 状态持久化）。
func (m *PluginRuntimeManager) EnablePlugin(ctx context.Context, pluginID string) error {
	m.setStatus(pluginID, StatusLoading)
	if err := m.inProcess.EnablePlugin(ctx, pluginID); err != nil {
		m.setStatus(pluginID, StatusFailed)
		m.setReason(pluginID, err.Error())
		return err
	}
	m.setStatus(pluginID, StatusLoaded)
	return m.SetPluginEnabled(pluginID, true)
}

// DisablePlugin 禁用插件（lifecycle disable + 状态持久化）。
func (m *PluginRuntimeManager) DisablePlugin(ctx context.Context, pluginID string) error {
	if err := m.inProcess.DisablePlugin(ctx, pluginID); err != nil {
		return err
	}
	m.setStatus(pluginID, StatusNotLoaded)
	return m.SetPluginEnabled(pluginID, false)
}

// UnloadPlugin 卸载插件（lifecycle unload）。
func (m *PluginRuntimeManager) UnloadPlugin(ctx context.Context, pluginID string) error {
	if err := m.inProcess.UnloadPlugin(ctx, pluginID); err != nil {
		return err
	}
	m.setStatus(pluginID, StatusNotLoaded)
	return nil
}

// ReloadPlugin 卸载后重新加载并启用插件。
func (m *PluginRuntimeManager) ReloadPlugin(ctx context.Context, pluginID string) error {
	if err := m.inProcess.UnloadPlugin(ctx, pluginID); err != nil {
		if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != CodePluginNotFound {
			return err
		}
	}
	if err := m.inProcess.LoadPlugin(ctx, pluginID); err != nil {
		m.setStatus(pluginID, StatusFailed)
		m.setReason(pluginID, err.Error())
		return err
	}
	return m.EnablePlugin(ctx, pluginID)
}

func (m *PluginRuntimeManager) setStatus(pluginID, status string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[pluginID] = status
}

func (m *PluginRuntimeManager) setReason(pluginID, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reasons[pluginID] = reason
}

// PluginLoadStatuses 返回插件加载状态映射。
func (m *PluginRuntimeManager) PluginLoadStatuses() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]string{}
	for k, v := range m.statuses {
		out[k] = v
	}
	return out
}

// PluginLoadFailureReasons 返回插件加载失败原因映射。
func (m *PluginRuntimeManager) PluginLoadFailureReasons() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]string{}
	for k, v := range m.reasons {
		out[k] = v
	}
	return out
}

// PluginStateSnapshot 返回一致的运行状态快照（WebUI 使用）。
func (m *PluginRuntimeManager) PluginStateSnapshot() map[string]any {
	m.mu.RLock()
	started := m.started
	m.mu.RUnlock()

	statuses := m.PluginLoadStatuses()
	if !started {
		for id := range statuses {
			statuses[id] = StatusStopped
		}
	}
	return map[string]any{
		"statuses":        statuses,
		"failure_reasons": m.PluginLoadFailureReasons(),
		"running":         started,
		"usage_seconds":   m.PluginUsageSeconds(),
	}
}

// HandleMainConfigReload 处理主程序配置热重载：广播到子进程 Runner。
func (m *PluginRuntimeManager) HandleMainConfigReload(scope ConfigReloadScope) {
	m.mu.RLock()
	sub := m.subprocess
	m.mu.RUnlock()
	if sub == nil {
		return
	}
	sub.mu.Lock()
	rpc := sub.rpc
	sub.mu.Unlock()
	if rpc == nil {
		return
	}
	_ = rpc.Notify("plugin.config_updated", "", map[string]any{
		"config_scope":   string(scope),
		"config_version": time.Now().UTC().Format(time.RFC3339Nano),
		"config_data":    map[string]any{},
	})
}

// SortedPluginIDs 返回按字典序排列的已注册插件 ID。
func (m *PluginRuntimeManager) SortedPluginIDs() []string {
	ids := m.inProcess.PluginIDs()
	sort.Strings(ids)
	return ids
}

// ConfigEnvMap 生成 Runner 子进程启动所需的环境变量映射（便于测试与控制）。
//
// **新旧两套变量名都在里面**（新名优先）—— 还没升级的插件读旧名也能拿到正确值。
func (m *PluginRuntimeManager) ConfigEnvMap(group string, pluginDirs []string, hostVersion, sdkVersion string, forceCompat bool) map[string]string {
	out := map[string]string{
		EnvIPCAddress:               "stdio",
		EnvRunnerGroup:              group,
		EnvPluginDirs:               strings.Join(pluginDirs, string(os.PathListSeparator)),
		EnvHostVersion:              hostVersion,
		EnvForcePluginCompatibility: BuildForcePluginCompatibilityEnv(forceCompat),
		EnvSDKVersion:               sdkVersion,
	}
	for newName, legacyName := range legacyEnvAliases {
		if v, ok := out[newName]; ok {
			out[legacyName] = v
		}
	}
	return out
}
