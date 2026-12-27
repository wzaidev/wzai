// 工具 Provider 与进程内插件宿主的单元测试。
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/maibot/maibot/internal/llm"
	"github.com/stretchr/testify/require"
)

// modePtr 是事件桥测试用的模式指针（atomic 访问）。
var modePtr unsafe.Pointer

// writeTempFile 在临时目录写入文件并返回路径（用例辅助）。
func writeTempFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	return path
}

// newToolGroup 构造一个带工具组件的 SupervisorGroup，handler 可注入。
func newToolGroup(t *testing.T, handler func(ctx context.Context, args map[string]any) (map[string]any, error)) SupervisorGroup {
	t.Helper()
	registry := NewComponentRegistry()
	require.NoError(t, registry.RegisterComponent("search", "TOOL", "github.example.demo", map[string]any{
		"description":    "搜索网页",
		"parameters_raw": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
		"handler":        handler,
	}, "all", nil))
	return SupervisorGroup{
		GroupName: GroupBuiltin,
		Registry:  registry,
		Invoke: func(ctx context.Context, pluginID, componentName string, args map[string]any, timeoutMS int) (map[string]any, error) {
			entry, ok := registry.GetComponent(pluginID + "." + componentName)
			if !ok {
				return nil, NewRPCError(CodePluginNotFound, "组件不存在", nil)
			}
			if h, ok := entry.Metadata["handler"].(func(context.Context, map[string]any) (map[string]any, error)); ok {
				return h(ctx, args)
			}
			return map[string]any{"success": true}, nil
		},
	}
}

// TestToolProviderListAndInvoke 验证工具声明列表、参数 Schema 归一化与调用。
func TestToolProviderListAndInvoke(t *testing.T) {
	invoked := false
	group := newToolGroup(t, func(_ context.Context, args map[string]any) (map[string]any, error) {
		invoked = true
		query, _ := args["args"].(map[string]any)["query"].(string)
		return map[string]any{"success": true, "result": "命中:" + query}, nil
	})
	provider := &ToolProviderSource{Groups: []SupervisorGroup{group}}

	// 工具声明列表。
	tools := provider.ListTools("sess-1")
	require.Len(t, tools, 1)
	require.Equal(t, "github.example.demo.search", tools[0].Name)
	require.Equal(t, "搜索网页", tools[0].Description)
	require.Equal(t, "plugin.invoke_tool", tools[0].InvokeMethod)
	require.Equal(t, "object", tools[0].Parameters["type"])

	// OpenAI function-calling 风格定义。
	defs := provider.LLMToolDefinitions("sess-1")
	require.Len(t, defs, 1)
	require.Equal(t, "github.example.demo.search", defs[0]["name"])
	require.Equal(t, "搜索网页", defs[0]["description"])
	params, ok := defs[0]["parameters"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "object", params["type"])

	// 调用工具：args 被包进 {"args": ...}。
	payload, err := provider.InvokeTool(context.Background(), "github.example.demo", "search",
		map[string]any{"query": "wzai"}, 1000)
	require.NoError(t, err)
	require.Equal(t, "命中:wzai", payload["result"])
	require.True(t, invoked)

	// 工具不存在时报 E_PLUGIN_NOT_FOUND。
	_, err = provider.InvokeTool(context.Background(), "github.example.demo", "missing", nil, 1000)
	var rpcErr *RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, CodePluginNotFound, rpcErr.Code)
}

// TestToolProviderDisabledDenied 验证被禁用的工具拒绝调用（E_CAPABILITY_DENIED）。
func TestToolProviderDisabledDenied(t *testing.T) {
	group := newToolGroup(t, func(context.Context, map[string]any) (map[string]any, error) {
		return map[string]any{"success": true}, nil
	})
	group.Registry.ToggleComponentStatus("github.example.demo.search", false, "")
	provider := &ToolProviderSource{Groups: []SupervisorGroup{group}}

	// 禁用后不再出现在声明列表。
	require.Empty(t, provider.ListTools("sess-1"))

	_, err := provider.InvokeTool(context.Background(), "github.example.demo", "search", nil, 1000)
	var rpcErr *RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, CodeCapabilityDenied, rpcErr.Code)
}

// TestToolParametersSchemaVariants 验证参数声明的多种形式的归一化。
func TestToolParametersSchemaVariants(t *testing.T) {
	// 顶层属性映射：bool 的 required 移入 required 数组。
	schema := ToolParametersSchema(&ComponentEntry{
		ParametersRaw: map[string]any{
			"query": map[string]any{"type": "string", "required": true},
			"limit": map[string]any{"type": "integer"},
		},
	})
	require.Equal(t, "object", schema["type"])
	props := schema["properties"].(map[string]any)
	require.Contains(t, props, "query")
	require.NotContains(t, props["query"].(map[string]any), "required")
	require.Equal(t, []string{"query"}, schema["required"])

	// 已是对象级 Schema 时原样返回。
	objectSchema := map[string]any{"type": "object", "properties": map[string]any{}}
	require.Equal(t, objectSchema, ToolParametersSchema(&ComponentEntry{ParametersRaw: objectSchema}))

	// 无声明时返回空对象 Schema。
	schema = ToolParametersSchema(&ComponentEntry{})
	require.Equal(t, "object", schema["type"])
	require.Empty(t, schema["properties"])
}

// TestToolProviderLLMToolOptionConversion 验证插件工具声明可转换为 llm.ToolOption
// 并携带可反序列化的参数 Schema（对应 LLM 调用链路的对接契约）。
func TestToolProviderLLMToolOptionConversion(t *testing.T) {
	group := newToolGroup(t, func(context.Context, map[string]any) (map[string]any, error) {
		return map[string]any{"success": true}, nil
	})
	provider := &ToolProviderSource{Groups: []SupervisorGroup{group}}

	tools := provider.ListTools("")
	require.Len(t, tools, 1)

	// 转换为 llm.ToolOption（模型调用层的工具声明）。
	options := make([]llm.ToolOption, 0, len(tools))
	for _, tool := range tools {
		options = append(options, llm.ToolOption{
			Name:        tool.Name,
			Description: tool.Description,
			Parameters:  tool.Parameters,
		})
	}
	require.Len(t, options, 1)
	require.Equal(t, "github.example.demo.search", options[0].Name)
	require.Equal(t, "搜索网页", options[0].Description)
	require.Equal(t, "object", options[0].Parameters["type"])

	// 参数 Schema 可被 JSON 编码（OpenAI function-calling 载荷要求）。
	data, err := json.Marshal(options[0])
	require.NoError(t, err)
	require.Contains(t, string(data), `"name":"github.example.demo.search"`)
	require.Contains(t, string(data), `"type":"object"`)

	// ChatRequest 可携带该工具选项。
	request := llm.ChatRequest{Tools: options, ToolChoice: "auto"}
	require.Len(t, request.Tools, 1)
	require.Equal(t, "auto", request.ToolChoice)
}

// stubManifest 构造一份能通过 ParseManifest 校验的 manifest。
func stubManifest(id string) *PluginManifest {
	return &PluginManifest{
		ManifestVersion: 2,
		ID:              id,
		Name:            "桩插件",
		Version:         "1.0.0",
		Description:     "用于测试的桩插件",
		License:         "MIT",
		Author:          ManifestAuthor{Name: "测试", URL: "https://example.com/author"},
		URLs:            ManifestURLs{Repository: "https://github.com/example/demo"},
		HostApplication: ManifestVersionRange{MinVersion: "0.0.0", MaxVersion: "99.0.0"},
		SDK:             ManifestVersionRange{MinVersion: "0.0.0", MaxVersion: "99.0.0"},
		I18n:            ManifestI18n{DefaultLocale: "zh-CN"},
	}
}

// TestInProcessHostLifecycle 验证进程内宿主的注册与生命周期回调。
func TestInProcessHostLifecycle(t *testing.T) {
	host := NewInProcessHost(t.TempDir())

	events := []string{}
	plugin := &stubPlugin{
		manifest: stubManifest("github.example.stub"),
		onLoad: func(context.Context, PluginAPI) error {
			events = append(events, "load")
			return nil
		},
		onEnable: func(context.Context) error {
			events = append(events, "enable")
			return nil
		},
		onDisable: func(context.Context) error {
			events = append(events, "disable")
			return nil
		},
		onUnload: func(context.Context) error {
			events = append(events, "unload")
			return nil
		},
	}
	// Register 经 manifestToRaw 做 JSON 往返透传全部字段，
	// 因此 manifest 声明必须包含全部必填字段；字段缺失时被拒绝。
	incomplete := &stubPlugin{manifest: &PluginManifest{
		ManifestVersion: 2, ID: "github.example.incomplete", Name: "残缺", Version: "1.0.0",
	}}
	registerErr := host.Register(incomplete)
	require.Error(t, registerErr)
	require.Contains(t, registerErr.Error(), "manifest 校验失败")

	require.NoError(t, host.Register(plugin))

	// 未加载插件不在 LoadedPlugins 列表中。
	require.Empty(t, host.LoadedPlugins())

	// 未注册插件报错。
	var rpcErr *RPCError
	require.ErrorAs(t, host.LoadPlugin(context.Background(), "github.example.missing"), &rpcErr)
	require.Equal(t, CodePluginNotFound, rpcErr.Code)

	// 加载 → 启用（重复启用幂等）。
	require.NoError(t, host.LoadPlugin(context.Background(), "github.example.stub"))
	require.Equal(t, []string{"load"}, events)
	require.NoError(t, host.EnablePlugin(context.Background(), "github.example.stub"))
	require.Equal(t, []string{"load", "enable"}, events)
	require.NoError(t, host.EnablePlugin(context.Context(nil), "github.example.stub"))
	require.Equal(t, []string{"load", "enable"}, events)
	require.Equal(t, []string{"github.example.stub"}, host.LoadedPlugins())

	// 组件注册 / 撤销经 PluginAPI 操作注册中心。
	plugin.api.RegisterComponent("demo", "COMMAND", map[string]any{"description": "演示"})
	require.Len(t, host.Registry().GetComponentsByPlugin("github.example.stub", true, ""), 1)
	require.NoError(t, plugin.api.UnregisterComponent("demo"))
	require.Empty(t, host.Registry().GetComponentsByPlugin("github.example.stub", true, ""))

	// 禁用 → 卸载。
	require.NoError(t, host.DisablePlugin(context.Background(), "github.example.stub"))
	require.Equal(t, []string{"load", "enable", "disable"}, events)
	require.NoError(t, host.UnloadPlugin(context.Background(), "github.example.stub"))
	require.Equal(t, []string{"load", "enable", "disable", "unload"}, events)
	require.Empty(t, host.LoadedPlugins())

	// 快照与重复注册校验。
	snapshot := host.Snapshot()
	require.True(t, snapshot["github.example.stub"]["loaded"] == false)
	require.Error(t, host.Register(plugin)) // 重复注册
	require.Error(t, host.Register(&stubPlugin{manifest: nil}))
}

// stubPlugin 是测试用的 InProcessPlugin 实现，记录 API 引用与生命周期事件。
type stubPlugin struct {
	manifest  *PluginManifest
	api       PluginAPI
	onLoad    func(context.Context, PluginAPI) error
	onEnable  func(context.Context) error
	onDisable func(context.Context) error
	onUnload  func(context.Context) error
}

func (p *stubPlugin) Manifest() *PluginManifest { return p.manifest }

func (p *stubPlugin) OnLoad(ctx context.Context, api PluginAPI) error {
	p.api = api
	if p.onLoad != nil {
		return p.onLoad(ctx, api)
	}
	return nil
}

func (p *stubPlugin) OnEnable(ctx context.Context) error {
	if p.onEnable != nil {
		return p.onEnable(ctx)
	}
	return nil
}

func (p *stubPlugin) OnDisable(ctx context.Context) error {
	if p.onDisable != nil {
		return p.onDisable(ctx)
	}
	return nil
}

func (p *stubPlugin) OnUnload(ctx context.Context) error {
	if p.onUnload != nil {
		return p.onUnload(ctx)
	}
	return nil
}

// TestInProcessInvokeComponent 验证进程内组件调用走 metadata["handler"]。
func TestInProcessInvokeComponent(t *testing.T) {
	host := NewInProcessHost(t.TempDir())
	plugin := &stubPlugin{manifest: stubManifest("github.example.stub")}
	require.NoError(t, host.Register(plugin))
	require.NoError(t, host.LoadPlugin(context.Background(), "github.example.stub"))
	require.NoError(t, host.EnablePlugin(context.Background(), "github.example.stub"))

	require.NoError(t, plugin.api.RegisterComponent("echo", "TOOL", map[string]any{
		"description": "回显",
		"handler": func(_ context.Context, args map[string]any) (map[string]any, error) {
			return map[string]any{"success": true, "text": args["text"]}, nil
		},
	}))

	payload, err := host.invokeComponent(context.Background(), "github.example.stub", "echo",
		map[string]any{"text": "hi"})
	require.NoError(t, err)
	require.Equal(t, "hi", payload["text"])

	// 不存在的组件返回 E_PLUGIN_NOT_FOUND。
	_, err = host.invokeComponent(context.Background(), "github.example.stub", "missing", nil)
	var rpcErr *RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, CodePluginNotFound, rpcErr.Code)

	// SupervisorGroup 视图正确暴露分组与注册中心。
	group := host.SupervisorGroup()
	require.Equal(t, GroupBuiltin, group.GroupName)
	require.NotNil(t, group.Registry)
	payload, err = group.Invoke(context.Background(), "github.example.stub", "echo", map[string]any{"text": "x"}, 1000)
	require.NoError(t, err)
	require.Equal(t, "x", payload["text"])

	// 插件 ID 与目录访问。
	require.Equal(t, "github.example.stub", plugin.api.PluginID())
	require.NotEmpty(t, plugin.api.DataDir())
	require.NotEmpty(t, plugin.api.RuntimeDir())
}

// TestUsageTrackerReconcileAndSaveLoad 验证使用时长结算与持久化往返。
func TestUsageTrackerReconcileAndSaveLoad(t *testing.T) {
	path := t.TempDir() + "/plugin_usage.json"
	tracker := NewPluginUsageTracker(path)

	current := int64(1_700_000_000) // 秒
	tracker.SetClock(func() time.Time { return time.Unix(current, 0) })

	// 插件 p1 运行 10 秒后离开运行集合，累计应结算 10s。
	tracker.Reconcile([]string{"p1"})
	current += 10
	tracker.Reconcile([]string{"p1"}) // 重复通知不重置起点
	current += 5
	tracker.Reconcile(nil)
	snapshot := tracker.Snapshot()
	require.InDelta(t, 15.0, snapshot["p1"], 0.001)

	// p2 运行中：快照包含运行区间。
	tracker.Reconcile([]string{"p2"})
	current += 3
	snapshot = tracker.Snapshot()
	require.InDelta(t, 3.0, snapshot["p2"], 0.001)

	// p2 离开运行集合后结算 3s。
	tracker.Reconcile(nil)
	snapshot = tracker.Snapshot()
	require.InDelta(t, 3.0, snapshot["p2"], 0.001)

	// 保存后重新加载：只保留已结算的累计值，运行中插件的起点不跨进程。
	require.NoError(t, tracker.Save())
	reloaded := NewPluginUsageTracker(path)
	require.NoError(t, reloaded.Load())
	reloaded.SetClock(func() time.Time { return time.Unix(current, 0) })
	snapshot = reloaded.Snapshot()
	require.InDelta(t, 15.0, snapshot["p1"], 0.001)
	require.InDelta(t, 3.0, snapshot["p2"], 0.001)

	// 文件缺失与格式错误处理。
	missing := NewPluginUsageTracker(t.TempDir() + "/missing.json")
	require.NoError(t, missing.Load())
	bad := NewPluginUsageTracker(writeTempFile(t, "bad_usage.json", []byte("not json")))
	require.Error(t, bad.Load())
	wrongVersion := NewPluginUsageTracker(writeTempFile(t, "wrong_version.json",
		[]byte(`{"version": 2, "usage_seconds": {}}`)))
	require.Error(t, wrongVersion.Load())
}

// TestEventBridgeDispatch 验证事件桥按 weight 顺序调用 intercept 处理器并支持拦截。
func TestEventBridgeDispatch(t *testing.T) {
	registry := NewComponentRegistry()
	require.NoError(t, registry.RegisterComponent("low", "EVENT_HANDLER", "a.plugin",
		map[string]any{"event_type": "message.received", "weight": 1, "intercept_message": true}, "all", nil))
	require.NoError(t, registry.RegisterComponent("high", "EVENT_HANDLER", "a.plugin",
		map[string]any{"event_type": "message.received", "weight": 9, "intercept_message": true}, "all", nil))
	// async 处理器：不设置 intercept_message。
	require.NoError(t, registry.RegisterComponent("async", "EVENT_HANDLER", "a.plugin",
		map[string]any{"event_type": "message.received", "weight": 5}, "all", nil))

	var calls []string
	var mu sync.Mutex
	// modePtr 控制处理器行为："intercept_stop" / "pass" / "async_fail"。
	// 该值被同步与异步处理器并发读取，必须用原子指针访问。
	mode := "intercept_stop"
	atomic.StorePointer(&modePtr, unsafe.Pointer(&mode))
	setMode := func(m string) { atomic.StorePointer(&modePtr, unsafe.Pointer(&m)) }
	group := SupervisorGroup{
		GroupName: GroupBuiltin,
		Registry:  registry,
		Invoke: func(_ context.Context, _, componentName string, args map[string]any, _ int) (map[string]any, error) {
			mu.Lock()
			defer mu.Unlock()
			// calls 与后续分支共用同一把锁，保证 async 协程中的写入互斥。
			calls = append(calls, componentName)
			current := *(*string)(atomic.LoadPointer(&modePtr))
			switch current {
			case "intercept_stop":
				if componentName == "high" {
					return map[string]any{"continue_processing": false}, nil
				}
			case "async_fail":
				return nil, errors.New("异步失败")
			}
			return map[string]any{"success": true}, nil
		},
	}
	bridge := NewEventBridge([]SupervisorGroup{group})

	// weight 高的 intercept 处理器先执行；返回 continue_processing=false 时事件被拦截。
	// 注意 async 处理器同时也会被派发，但不在同步 calls 里等待。
	result := bridge.DispatchEvent(context.Background(), "message.received",
		map[string]any{"message_id": "m-1"}, nil)
	require.False(t, result.Continue)
	mu.Lock()
	require.Equal(t, []string{"high"}, calls)
	calls = nil
	mu.Unlock()

	// 拦截型处理器返回成功（未要求停止）时事件继续；async 处理器异步执行并携带 extraArgs。
	setMode("pass")
	result = bridge.DispatchEvent(context.Background(), "message.received",
		map[string]any{"message_id": "m-2"}, map[string]any{"extra": "x"})
	require.True(t, result.Continue)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		// 同步 intercept 处理器（high/low）各一次，加上 async 处理器共 3 次。
		return len(calls) == 3
	}, 3*time.Second, 10*time.Millisecond)

	// intercept 处理器失败不影响事件继续（错误仅记录）。
	setMode("async_fail")
	result = bridge.DispatchEvent(context.Background(), "message.received", nil, nil)
	require.True(t, result.Continue)
	require.NotEmpty(t, result.Errors) // 同步失败记录到 Errors，但不拦截

	// 无处理器时直接通过。
	empty := NewEventBridge([]SupervisorGroup{{
		GroupName: GroupBuiltin, Registry: NewComponentRegistry(),
		Invoke: func(context.Context, string, string, map[string]any, int) (map[string]any, error) {
			return nil, errors.New("不应被调用")
		},
	}})
	result = empty.DispatchEvent(context.Background(), "message.unknown", nil, nil)
	require.True(t, result.Continue)
	require.Empty(t, result.Errors)
}
