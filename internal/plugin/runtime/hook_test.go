// 命名 Hook 规格、参数模型校验与 Hook 分发器的单元测试。
package runtime

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNormalizeParametersSchema 验证 Hook 参数模型规范化为对象级 JSON Schema。
func TestNormalizeParametersSchema(t *testing.T) {
	// 空模型返回空 Schema。
	schema, err := NormalizeParametersSchema(nil)
	require.NoError(t, err)
	require.Empty(t, schema)

	// 顶层是属性映射时包装为对象级 Schema。
	schema, err = NormalizeParametersSchema(map[string]any{
		"message": map[string]any{"type": "object"},
	})
	require.NoError(t, err)
	require.Equal(t, "object", schema["type"])
	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	require.Contains(t, props, "message")

	// 已经是对象级 Schema 时原样保留。
	original := map[string]any{
		"type":       "object",
		"properties": map[string]any{"a": map[string]any{"type": "string"}},
		"required":   []any{"a"},
	}
	schema, err = NormalizeParametersSchema(original)
	require.NoError(t, err)
	require.Equal(t, "object", schema["type"])
	require.Equal(t, []any{"a"}, schema["required"])

	// 非对象类型必须报错。
	_, err = NormalizeParametersSchema(map[string]any{"type": "string"})
	require.ErrorIs(t, err, ErrBadHookSchema{})
}

// TestHookSpecRegistry 验证规格注册、规范化与注销。
func TestHookSpecRegistry(t *testing.T) {
	registry := NewHookSpecRegistry()

	// 空名称与非法 Schema 都拒绝注册。
	_, err := registry.RegisterHookSpec(HookSpec{})
	require.ErrorIs(t, err, ErrEmptyHookName{})
	_, err = registry.RegisterHookSpec(HookSpec{
		Name:             "x.y",
		ParametersSchema: map[string]any{"type": "string"},
	})
	require.ErrorIs(t, err, ErrBadHookSchema{})

	// 注册成功后名称/描述去空白，负超时归零。
	spec, err := registry.RegisterHookSpec(HookSpec{
		Name:             " chat.message.pre_process ",
		Description:      " 描述 ",
		ParametersSchema: map[string]any{"message": map[string]any{"type": "object"}},
		DefaultTimeoutMS: -1,
		AllowBlocking:    true,
	})
	require.NoError(t, err)
	require.Equal(t, "chat.message.pre_process", spec.Name)
	require.Equal(t, "描述", spec.Description)
	require.Equal(t, 0, spec.DefaultTimeoutMS)

	got, ok := registry.GetHookSpec("chat.message.pre_process")
	require.True(t, ok)
	require.Equal(t, "object", got.ParametersSchema["type"])

	// 列表按名称升序。
	_, err = registry.RegisterHookSpec(HookSpec{Name: "a.hook"})
	require.NoError(t, err)
	listed := registry.ListHookSpecs()
	require.Len(t, listed, 2)
	require.Equal(t, "a.hook", listed[0].Name)

	// 注销。
	require.True(t, registry.UnregisterHookSpec("a.hook"))
	require.False(t, registry.UnregisterHookSpec("a.hook"))
	_, ok = registry.GetHookSpec("")
	require.False(t, ok)

	registry.Clear()
	require.Empty(t, registry.ListHookSpecs())
}

// TestValidateHookPayloadSchema 验证按 required 字段做轻量载荷校验。
func TestValidateHookPayloadSchema(t *testing.T) {
	schema := map[string]any{
		"type":     "object",
		"required": []any{"message", "command_name"},
	}
	// 缺少必填字段。
	err := ValidateHookPayloadSchema(map[string]any{"message": map[string]any{}}, schema)
	require.Error(t, err)
	require.Contains(t, err.Error(), "command_name")

	// 必填字段齐全（值可以为 nil）。
	require.NoError(t, ValidateHookPayloadSchema(map[string]any{
		"message":      nil,
		"command_name": "x",
	}, schema))

	// 空 Schema 不做校验。
	require.NoError(t, ValidateHookPayloadSchema(nil, nil))
}

// TestRegisterBuiltinHookSpecs 验证内置 Hook 目录与外部注册器注入。
func TestRegisterBuiltinHookSpecs(t *testing.T) {
	registry := NewHookSpecRegistry()
	specs := RegisterBuiltinHookSpecs(registry)
	require.Len(t, specs, 3)

	names := []string{}
	for _, spec := range registry.ListHookSpecs() {
		names = append(names, spec.Name)
	}
	require.Contains(t, names, "chat.command.before_execute")
	require.Contains(t, names, "chat.command.after_execute")
	require.Contains(t, names, "chat.message.pre_process")

	// 外部模块可追加 Hook 规格。
	RegisterExtraHookSpecRegistrar(func(r *HookSpecRegistry) []HookSpec {
		registered, _ := r.RegisterHookSpecs([]HookSpec{{Name: "extra.hook", AllowBlocking: true}})
		return registered
	})
	another := NewHookSpecRegistry()
	specs = RegisterBuiltinHookSpecs(another)
	require.Len(t, specs, 4)
	_, ok := another.GetHookSpec("extra.hook")
	require.True(t, ok)
}

// newHookTestDispatcher 构造一个只含单个分组的分发器，invoke 记录调用顺序。
func newHookTestDispatcher(t *testing.T, registry *ComponentRegistry, invoke InvokePluginFunc) *HookDispatcher {
	t.Helper()
	return NewHookDispatcher([]SupervisorGroup{{
		GroupName: GroupBuiltin,
		Registry:  registry,
		Invoke:    invoke,
	}}, NewHookSpecRegistry(), 1000)
}

// TestHookDispatcherOrdering 验证分发顺序：blocking 先于 observe，
// early < normal < late，内置分组先于第三方分组。
func TestHookDispatcherOrdering(t *testing.T) {
	builtinRegistry := NewComponentRegistry()
	thirdPartyRegistry := NewComponentRegistry()

	// 内置分组：late / early / 同序不同插件 / observe。
	require.NoError(t, builtinRegistry.RegisterComponent("late", "HOOK_HANDLER", "b.plugin",
		map[string]any{"hook": "test.order", "mode": "blocking", "order": "late"}, "all", nil))
	require.NoError(t, builtinRegistry.RegisterComponent("early", "HOOK_HANDLER", "b.plugin",
		map[string]any{"hook": "test.order", "mode": "blocking", "order": "early"}, "all", nil))
	require.NoError(t, builtinRegistry.RegisterComponent("early", "HOOK_HANDLER", "a.plugin",
		map[string]any{"hook": "test.order", "mode": "blocking", "order": "early"}, "all", nil))
	require.NoError(t, builtinRegistry.RegisterComponent("observe", "HOOK_HANDLER", "b.plugin",
		map[string]any{"hook": "test.order", "mode": "observe"}, "all", nil))
	// 第三方分组：同为 early，但排在全部内置处理器之后。
	require.NoError(t, thirdPartyRegistry.RegisterComponent("early", "HOOK_HANDLER", "c.plugin",
		map[string]any{"hook": "test.order", "mode": "blocking", "order": "early"}, "all", nil))

	var mu sync.Mutex
	var calls []string
	record := func(group string) InvokePluginFunc {
		return func(_ context.Context, pluginID, componentName string, _ map[string]any, _ int) (map[string]any, error) {
			mu.Lock()
			calls = append(calls, group+"/"+pluginID+"."+componentName)
			mu.Unlock()
			return map[string]any{"success": true}, nil
		}
	}
	dispatcher := NewHookDispatcher([]SupervisorGroup{
		{GroupName: GroupBuiltin, Registry: builtinRegistry, Invoke: record(GroupBuiltin)},
		{GroupName: GroupThirdParty, Registry: thirdPartyRegistry, Invoke: record(GroupThirdParty)},
	}, NewHookSpecRegistry(), 1000)

	result := dispatcher.InvokeHook(context.Background(), "test.order", map[string]any{"value": 1})
	require.False(t, result.Aborted)
	require.Empty(t, result.Errors)

	// 观察型处理器异步执行，等待其完成后再统一断言。
	dispatcher.WaitObserve()
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{
		"builtin/a.plugin.early",
		"builtin/b.plugin.early",
		"third_party/c.plugin.early",
		"builtin/b.plugin.late",
		"builtin/b.plugin.observe",
	}, calls)
}

// TestHookDispatcherAbortStopsChain 验证 abort 动作会中止后续处理器。
func TestHookDispatcherAbortStopsChain(t *testing.T) {
	registry := NewComponentRegistry()
	require.NoError(t, registry.RegisterComponent("abort", "HOOK_HANDLER", "a.plugin",
		map[string]any{"hook": "test.abort", "order": "early"}, "all", nil))
	require.NoError(t, registry.RegisterComponent("after", "HOOK_HANDLER", "b.plugin",
		map[string]any{"hook": "test.abort", "order": "late"}, "all", nil))

	var mu sync.Mutex
	var called []string
	dispatcher := newHookTestDispatcher(t, registry,
		func(_ context.Context, _, componentName string, _ map[string]any, _ int) (map[string]any, error) {
			mu.Lock()
			called = append(called, componentName)
			mu.Unlock()
			if componentName == "abort" {
				return map[string]any{"success": true, "action": "abort"}, nil
			}
			return map[string]any{"success": true}, nil
		})

	result := dispatcher.InvokeHook(context.Background(), "test.abort", nil)
	require.True(t, result.Aborted)
	require.Equal(t, "a.plugin.abort", result.StoppedBy)
	mu.Lock()
	require.Equal(t, []string{"abort"}, called)
	mu.Unlock()

	// Hook 规格禁止 abort 时忽略中止请求并记录错误。
	noAbortRegistry := NewComponentRegistry()
	require.NoError(t, noAbortRegistry.RegisterComponent("abort", "HOOK_HANDLER", "a.plugin",
		map[string]any{"hook": "test.noabort"}, "all", nil))
	noAbort := newHookTestDispatcher(t, noAbortRegistry,
		func(_ context.Context, _, _ string, _ map[string]any, _ int) (map[string]any, error) {
			return map[string]any{"success": true, "action": "abort"}, nil
		})
	require.NoError(t, noAbort.RegisterHookSpec(HookSpec{Name: "test.noabort", AllowBlocking: true, AllowAbort: false}))
	result = noAbort.InvokeHook(context.Background(), "test.noabort", nil)
	require.False(t, result.Aborted)
	require.NotEmpty(t, result.Errors)
}

// TestHookDispatcherModifiedKwargs 验证 blocking 处理器可修改 kwargs，
// 后续处理器能看到修改后的值。
func TestHookDispatcherModifiedKwargs(t *testing.T) {
	registry := NewComponentRegistry()
	require.NoError(t, registry.RegisterComponent("first", "HOOK_HANDLER", "a.plugin",
		map[string]any{"hook": "test.kwargs", "order": "early"}, "all", nil))
	require.NoError(t, registry.RegisterComponent("second", "HOOK_HANDLER", "b.plugin",
		map[string]any{"hook": "test.kwargs", "order": "late"}, "all", nil))

	var mu sync.Mutex
	seen := []map[string]any{}
	dispatcher := newHookTestDispatcher(t, registry,
		func(_ context.Context, _, componentName string, args map[string]any, _ int) (map[string]any, error) {
			mu.Lock()
			seen = append(seen, deepCopyMap(args))
			mu.Unlock()
			if componentName == "first" {
				return map[string]any{
					"success":         true,
					"modified_kwargs": map[string]any{"value": "changed"},
				}, nil
			}
			return map[string]any{"success": true}, nil
		})

	result := dispatcher.InvokeHook(context.Background(), "test.kwargs", map[string]any{"value": "original"})
	require.Equal(t, "changed", result.Kwargs["value"])

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, seen, 2)
	require.Equal(t, "original", seen[0]["value"])
	require.Equal(t, "changed", seen[1]["value"])
	// hook_name 始终随参数下发。
	require.Equal(t, "test.kwargs", seen[0]["hook_name"])
}

// TestHookDispatcherErrorPolicy 验证处理器执行失败且 error_policy=abort 时中止。
func TestHookDispatcherErrorPolicy(t *testing.T) {
	registry := NewComponentRegistry()
	require.NoError(t, registry.RegisterComponent("boom", "HOOK_HANDLER", "a.plugin",
		map[string]any{"hook": "test.error", "error_policy": "abort"}, "all", nil))
	dispatcher := newHookTestDispatcher(t, registry,
		func(_ context.Context, _, _ string, _ map[string]any, _ int) (map[string]any, error) {
			return nil, errors.New("boom")
		})

	result := dispatcher.InvokeHook(context.Background(), "test.error", nil)
	require.True(t, result.Aborted)
	require.Equal(t, "a.plugin.boom", result.StoppedBy)
	require.NotEmpty(t, result.Errors)

	// 非法 Hook 名称返回错误而不是 panic。
	result = dispatcher.InvokeHook(context.Background(), "  ", nil)
	require.NotEmpty(t, result.Errors)
}
