package runtime

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
)

// HookHandlerExecutionResult 是单个 HookHandler 的执行结果。
type HookHandlerExecutionResult struct {
	HandlerName    string
	PluginID       string
	Success        bool
	Action         string // continue / abort
	ModifiedKwargs map[string]any
	CustomResult   any
	ErrorMessage   string
}

// HookDispatchResult 是一次命名 Hook 调用的聚合结果。
type HookDispatchResult struct {
	HookName      string
	Kwargs        map[string]any
	Aborted       bool
	StoppedBy     string
	CustomResults []any
	Errors        []string
}

// hookTarget 内部使用的 Hook 调度目标。
type hookTarget struct {
	invoke     InvokePluginFunc
	entry      *ComponentEntry
	sourceRank int
}

// InvokePluginFunc 是调用某个插件组件的回调：
// (plugin_id, component_name, args) -> response payload。
type InvokePluginFunc func(ctx context.Context, pluginID, componentName string, args map[string]any, timeoutMS int) (map[string]any, error)

// SupervisorSource 返回 Supervisor 来源（builtin / third_party）。
type SupervisorSource func() string

// SupervisorGroup 是一组插件调用端点，按 group 顺序参与 Hook 分发。
type SupervisorGroup struct {
	// GroupName 是分组名（builtin / third_party）。
	GroupName string
	// Registry 是该组已注册组件的查询入口。
	Registry *ComponentRegistry
	// Invoke 调用该组内插件组件。
	Invoke InvokePluginFunc
}

// DefaultHookTimeoutMS 读取系统级默认 Hook 超时（与 PluginRuntimeConfig 一致）。
// Python 版从 global_config.plugin_runtime.hook_blocking_timeout_sec 读取，
// 默认 60s；Go 版配置默认 10s，这里提供与配置结构一致的回退。
func DefaultHookTimeoutMS(timeoutSec float64) int {
	if timeoutSec <= 0 {
		timeoutSec = 60.0
	}
	ms := int(timeoutSec * 1000)
	if ms < 1 {
		ms = 1
	}
	return ms
}

// HookDispatcher 是命名 Hook 分发器。
//
// 排序规则与 Python 版一致：
//  1. blocking 先于 observe
//  2. early 先于 normal 先于 late
//  3. 内置插件先于第三方插件
//  4. plugin_id
//  5. handler_name
type HookDispatcher struct {
	mu               sync.Mutex
	groups           []SupervisorGroup
	specRegistry     *HookSpecRegistry
	defaultTimeoutMS int
	observeWG        sync.WaitGroup
	log              *logger.Logger
}

// NewHookDispatcher 创建 Hook 分发器。
func NewHookDispatcher(groups []SupervisorGroup, specRegistry *HookSpecRegistry, defaultTimeoutMS int) *HookDispatcher {
	if specRegistry == nil {
		specRegistry = NewHookSpecRegistry()
	}
	if defaultTimeoutMS <= 0 {
		defaultTimeoutMS = 60000
	}
	return &HookDispatcher{
		groups:           groups,
		specRegistry:     specRegistry,
		defaultTimeoutMS: defaultTimeoutMS,
		log:              logger.Get("plugin_runtime.hook_dispatcher"),
	}
}

// RegisterHookSpec 注册单个命名 Hook 规格。
func (d *HookDispatcher) RegisterHookSpec(spec HookSpec) error {
	_, err := d.specRegistry.RegisterHookSpec(spec)
	return err
}

// RegisterHookSpecs 批量注册命名 Hook 规格。
func (d *HookDispatcher) RegisterHookSpecs(specs []HookSpec) error {
	_, err := d.specRegistry.RegisterHookSpecs(specs)
	return err
}

// GetHookSpec 获取 Hook 规格；未显式注册时返回系统默认规格。
func (d *HookDispatcher) GetHookSpec(hookName string) HookSpec {
	name, err := NormalizeHookName(hookName)
	if err != nil {
		return HookSpec{}
	}
	if spec, ok := d.specRegistry.GetHookSpec(name); ok {
		return spec
	}
	return HookSpec{
		Name:                name,
		ParametersSchema:    map[string]any{},
		DefaultTimeoutMS:    d.defaultTimeoutMS,
		AllowBlocking:       true,
		AllowObserve:        true,
		AllowAbort:          true,
		AllowKwargsMutation: true,
	}
}

// ListHookSpecs 返回全部显式注册的 Hook 规格。
func (d *HookDispatcher) ListHookSpecs() []HookSpec { return d.specRegistry.ListHookSpecs() }

// InvokeHook 触发一次命名 Hook 调用。
// kwargs 是传给处理器的参数字典；返回聚合结果。
func (d *HookDispatcher) InvokeHook(ctx context.Context, hookName string, kwargs map[string]any) *HookDispatchResult {
	name, err := NormalizeHookName(hookName)
	if err != nil {
		return &HookDispatchResult{HookName: hookName, Kwargs: map[string]any{}, Errors: []string{err.Error()}}
	}
	if kwargs == nil {
		kwargs = map[string]any{}
	}
	result := &HookDispatchResult{HookName: name, Kwargs: deepCopyMap(kwargs)}
	if ctx.Err() != nil {
		return result
	}

	targets := d.collectInvocationTargets(name)
	if len(targets) == 0 {
		return result
	}

	spec := d.GetHookSpec(name)
	for _, target := range targets {
		if ctx.Err() != nil {
			return result
		}
		if target.entry.IsObserve() {
			d.scheduleObserveHandler(name, spec, target, result.Kwargs)
			continue
		}
		if !spec.AllowBlocking {
			msg := fmt.Sprintf("Hook %s 不允许 blocking 处理器，已跳过 %s", name, target.entry.FullName)
			d.log.Warnf("%s", msg)
			result.Errors = append(result.Errors, msg)
			continue
		}
		execResult := d.invokeHandler(ctx, name, spec, target, result.Kwargs)
		d.mergeBlockingResult(spec, target, execResult, result)
		if result.Aborted {
			break
		}
	}
	return result
}

// WaitObserve 等待全部观察型处理器完成（关停流程使用）。
func (d *HookDispatcher) WaitObserve() { d.observeWG.Wait() }

func (d *HookDispatcher) collectInvocationTargets(hookName string) []hookTarget {
	var targets []hookTarget
	for _, group := range d.groups {
		sourceRank := 0
		if group.GroupName != GroupBuiltin {
			sourceRank = 1
		}
		for _, entry := range group.Registry.GetHookHandlers(hookName, true, "") {
			targets = append(targets, hookTarget{invoke: group.Invoke, entry: entry, sourceRank: sourceRank})
		}
	}
	sortTargets(targets)
	return targets
}

func sortTargets(targets []hookTarget) {
	for i := 1; i < len(targets); i++ {
		for j := i; j > 0; j-- {
			a, b := targets[j], targets[j-1]
			ka := [3]int{hookModeRank(a.entry.Mode), hookOrderRank(a.entry.Order), a.sourceRank}
			kb := [3]int{hookModeRank(b.entry.Mode), hookOrderRank(b.entry.Order), b.sourceRank}
			less := false
			for x := 0; x < 3; x++ {
				if ka[x] != kb[x] {
					less = ka[x] < kb[x]
					break
				}
			}
			if less {
				targets[j], targets[j-1] = targets[j-1], targets[j]
				continue
			}
			if ka == kb {
				if a.entry.PluginID < b.entry.PluginID ||
					(a.entry.PluginID == b.entry.PluginID && a.entry.Name < b.entry.Name) {
					targets[j], targets[j-1] = targets[j-1], targets[j]
				}
			}
			break
		}
	}
}

func (d *HookDispatcher) resolveTimeoutMS(spec HookSpec, target hookTarget) int {
	if target.entry.TimeoutMS > 0 {
		return target.entry.TimeoutMS
	}
	if spec.DefaultTimeoutMS > 0 {
		return spec.DefaultTimeoutMS
	}
	return d.defaultTimeoutMS
}

func (d *HookDispatcher) invokeHandler(ctx context.Context, hookName string, spec HookSpec, target hookTarget, kwargs map[string]any) HookHandlerExecutionResult {
	timeoutMS := d.resolveTimeoutMS(spec, target)
	args := map[string]any{"hook_name": hookName}
	for k, v := range kwargs {
		args[k] = v
	}
	if ctx.Err() != nil {
		return HookHandlerExecutionResult{HandlerName: target.entry.FullName, PluginID: target.entry.PluginID}
	}

	invokeCtx, cancel := context.WithTimeout(ctx, msDuration(timeoutMS))
	defer cancel()

	payload, err := target.invoke(invokeCtx, target.entry.PluginID, target.entry.Name, args, timeoutMS)
	if err != nil {
		errMsg := fmt.Sprintf("HookHandler %s 执行失败: %v", target.entry.FullName, err)
		d.log.Errorf("%s", errMsg)
		return HookHandlerExecutionResult{
			HandlerName: target.entry.FullName, PluginID: target.entry.PluginID,
			Success: false, ErrorMessage: errMsg,
		}
	}

	result := HookHandlerExecutionResult{
		HandlerName: target.entry.FullName,
		PluginID:    target.entry.PluginID,
		Success:     true,
		Action:      "continue",
	}
	if payload != nil {
		if s, ok := payload["success"].(bool); ok {
			result.Success = s
		}
		result.Action = normalizeHookAction(payload["action"])
		result.ModifiedKwargs = extractModifiedKwargs(payload["modified_kwargs"])
		result.CustomResult = payload["custom_result"]
		if em, ok := payload["error_message"].(string); ok {
			result.ErrorMessage = em
		}
	}
	return result
}

func normalizeHookAction(raw any) string {
	s := ""
	if v, ok := raw.(string); ok {
		s = strings.ToLower(strings.TrimSpace(v))
	}
	if s == "" {
		return "continue"
	}
	if s != "continue" && s != "abort" {
		return "continue"
	}
	return s
}

func extractModifiedKwargs(raw any) map[string]any {
	if raw == nil {
		return nil
	}
	if m, ok := raw.(map[string]any); ok {
		return m
	}
	return nil
}

func (d *HookDispatcher) mergeBlockingResult(spec HookSpec, target hookTarget, exec HookHandlerExecutionResult, result *HookDispatchResult) {
	if exec.CustomResult != nil {
		result.CustomResults = append(result.CustomResults, exec.CustomResult)
	}
	if !exec.Success {
		errMsg := exec.ErrorMessage
		if errMsg == "" {
			errMsg = fmt.Sprintf("HookHandler %s 执行失败", target.entry.FullName)
		}
		result.Errors = append(result.Errors, errMsg)
		d.applyErrorPolicy(target, spec, result, errMsg)
		return
	}
	if exec.ModifiedKwargs != nil {
		if spec.AllowKwargsMutation {
			result.Kwargs = deepCopyMap(exec.ModifiedKwargs)
		} else {
			msg := fmt.Sprintf("Hook %s 不允许修改 kwargs，已忽略 %s 的 modified_kwargs", result.HookName, target.entry.FullName)
			d.log.Warnf("%s", msg)
			result.Errors = append(result.Errors, msg)
		}
	}
	if exec.Action == "abort" {
		if spec.AllowAbort {
			result.Aborted = true
			result.StoppedBy = target.entry.FullName
			d.log.Infof("HookHandler %s 中止了 Hook %s", target.entry.FullName, result.HookName)
		} else {
			msg := fmt.Sprintf("Hook %s 不允许 abort，已忽略 %s 的 abort 请求", result.HookName, target.entry.FullName)
			d.log.Warnf("%s", msg)
			result.Errors = append(result.Errors, msg)
		}
	}
}

func (d *HookDispatcher) applyErrorPolicy(target hookTarget, spec HookSpec, result *HookDispatchResult, errMsg string) {
	if target.entry.ErrorPolicy != "abort" {
		return
	}
	if !spec.AllowAbort {
		d.log.Warnf("Hook %s 禁止 abort，已将 %s 的错误策略按 skip 处理", result.HookName, target.entry.FullName)
		return
	}
	result.Aborted = true
	result.StoppedBy = target.entry.FullName
	d.log.Warnf("HookHandler %s 因错误策略 abort 中止了 Hook %s: %s", target.entry.FullName, result.HookName, errMsg)
}

func (d *HookDispatcher) scheduleObserveHandler(hookName string, spec HookSpec, target hookTarget, kwargs map[string]any) {
	if !spec.AllowObserve {
		d.log.Warnf("Hook %s 不允许 observe 处理器，已跳过 %s", hookName, target.entry.FullName)
		return
	}
	snapshot := deepCopyMap(kwargs)
	d.observeWG.Add(1)
	go func() {
		defer d.observeWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), msDuration(d.resolveTimeoutMS(spec, target)))
		defer cancel()
		// 观察型处理器吞掉控制流副作用。
		_ = d.invokeHandler(ctx, hookName, spec, target, snapshot)
	}()
}
