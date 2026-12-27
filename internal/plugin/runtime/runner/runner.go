// Package runner 实现插件 Runner 主循环（子进程侧）。
//
// 对应 Python 版 src/plugin_runtime/runner/runner_main.py：
// 通过长度前缀 JSON 行协议与 Host 双向 RPC，加载插件目录，
// 注册组件、分发事件与 Hook 调用、上报日志。
//
// 典型用法（cmd/maisaka plugin-runner）：
//
//	r := runner.New(runner.Options{})
//	if err := r.Run(ctx); err != nil { ... }
//
// Runner 只依赖 runtime 包提供的协议与组件模型，不依赖 Host 的 Supervisor。
package runner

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
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// Options 控制 Runner 启动参数。
type Options struct {
	// Address 是 IPC 地址；"stdio" 表示 stdin/stdout，其余按 host:port 解析为 TCP。
	Address string
	// SessionToken 是握手用会话令牌。
	SessionToken string
	// PluginDirs 是需要加载的插件目录。
	PluginDirs []string
	// HostVersion 是 Host 版本号（用于 manifest 兼容校验）。
	HostVersion string
	// SDKVersion 是 SDK 版本号。
	SDKVersion string
	// RunnerGroup 是运行时分组名。
	RunnerGroup string
	// ForceCompatibility 是否跳过版本范围校验。
	ForceCompatibility bool
	// PluginTypeFilter 是 manifest plugin_type 过滤模式（空表示不过滤）。
	PluginTypeFilter string
	// BlockedPluginReasons 是 Host 预置的拒绝加载原因。
	BlockedPluginReasons map[string]string
}

// OptionsFromEnv 从环境变量构造 Options（Runner 由 SubprocessHost 拉起时使用）。
func OptionsFromEnv() Options {
	return Options{
		Address:      envOr(pluginruntime.EnvIPCAddress, "stdio"),
		SessionToken: pluginruntime.LookupEnv(pluginruntime.EnvSessionToken),
		PluginDirs:   splitPathList(pluginruntime.LookupEnv(pluginruntime.EnvPluginDirs)),
		HostVersion:  pluginruntime.LookupEnv(pluginruntime.EnvHostVersion),
		SDKVersion:   pluginruntime.LookupEnv(pluginruntime.EnvSDKVersion),
		RunnerGroup:  envOr(pluginruntime.EnvRunnerGroup, pluginruntime.GroupThirdParty),
		ForceCompatibility: pluginruntime.ParseForcePluginCompatibilityEnv(
			pluginruntime.LookupEnv(pluginruntime.EnvForcePluginCompatibility)),
		PluginTypeFilter:     pluginruntime.LookupEnv(pluginruntime.EnvPluginTypeFilter),
		BlockedPluginReasons: parseJSONMap(pluginruntime.LookupEnv(pluginruntime.EnvBlockedPluginReasons)),
	}
}

func envOr(key, fallback string) string {
	// 用 LookupEnv：新名优先，旧名（弃用别名）兜底。
	if v := pluginruntime.LookupEnv(key); v != "" {
		return v
	}
	return fallback
}

func splitPathList(raw string) []string {
	if raw == "" {
		return nil
	}
	return strings.Split(raw, string(os.PathListSeparator))
}

// parseJSONMap 解析 JSON 对象；解析失败时记录告警并返回 nil，
// 不再静默吞掉错误。
func parseJSONMap(raw string) map[string]string {
	if raw == "" {
		return nil
	}
	out := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		logger.Get("plugin_runtime.runner.env").Warnf("解析 %s 失败，已忽略: %v", pluginruntime.EnvBlockedPluginReasons, err)
		return nil
	}
	return out
}

// loadedPlugin 是 Runner 内已加载的插件描述。
type loadedPlugin struct {
	ID       string
	Name     string
	Version  string
	Type     string
	Dir      string
	Manifest *pluginruntime.PluginManifest
	// Handlers 以组件名索引，供 Host 端 invoke 调用。
	Handlers map[string]Handler
}

// Handler 是 Runner 内一个组件的执行体。
type Handler func(ctx context.Context, args map[string]any) (map[string]any, error)

// Runner 是插件 Runner 主循环。
type Runner struct {
	opts Options
	log  *logger.Logger

	mu      sync.RWMutex
	rpc     *pluginruntime.RPCConn
	plugins map[string]*loadedPlugin
	order   []string
	started time.Time

	// done 在 Runner 需要退出时被关闭（Host 关停通知、显式 Stop、连接断开）。
	done chan struct{}
	// stopOnce 保证 done 只被关闭一次、RPC 只被关闭一次。
	stopOnce sync.Once
}

// New 创建 Runner。
func New(opts Options) *Runner {
	if opts.Address == "" {
		opts.Address = "stdio"
	}
	if opts.RunnerGroup == "" {
		opts.RunnerGroup = pluginruntime.GroupThirdParty
	}
	if opts.SDKVersion == "" {
		opts.SDKVersion = pluginruntime.ProtocolVersion
	}
	return &Runner{
		opts:    opts,
		log:     logger.Get("plugin_runtime.runner." + opts.RunnerGroup),
		plugins: map[string]*loadedPlugin{},
		done:    make(chan struct{}),
	}
}

// rpcConn 返回当前 RPC 连接（可能为 nil）。
func (r *Runner) rpcConn() *pluginruntime.RPCConn {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.rpc
}

// Connect 建立到 Host 的连接并完成握手。
func (r *Runner) Connect(ctx context.Context) error {
	if r.rpcConn() != nil {
		return fmt.Errorf("Runner 已经连接到 Host")
	}
	var conn *pluginruntime.Conn
	if r.opts.Address == "stdio" {
		conn = pluginruntime.StdioConn()
	} else {
		c, err := pluginruntime.DialTCP(r.opts.Address)
		if err != nil {
			return err
		}
		conn = c
	}
	rpc := pluginruntime.NewRPCConn(conn, "runner")
	r.mu.Lock()
	r.rpc = rpc
	r.mu.Unlock()
	r.registerRunnerMethods(rpc)
	rpc.Start()

	// 握手：Host 侧对 runner.hello 返回 accepted。
	helloCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := rpc.Call(helloCtx, "runner.hello", "", map[string]any{
		"runner_id":     runnerID(),
		"sdk_version":   r.opts.SDKVersion,
		"session_token": r.opts.SessionToken,
	}, 10000)
	if err != nil {
		// 握手失败必须关闭连接，否则 TCP 连接与接收协程会一直泄漏。
		r.Close()
		return fmt.Errorf("Runner 握手失败: %w", err)
	}
	if accepted, ok := resp.Payload["accepted"].(bool); ok && !accepted {
		reason, _ := resp.Payload["reason"].(string)
		r.Close()
		return fmt.Errorf("握手被拒绝: %s", reason)
	}
	r.mu.Lock()
	r.started = time.Now()
	r.mu.Unlock()
	r.log.Infof("Runner 握手成功: host_version=%v", resp.Payload["host_version"])
	return nil
}

func runnerID() string {
	return fmt.Sprintf("runner-%d", time.Now().UnixNano())
}

// LoadPlugins 扫描并加载插件目录，注册组件消息到 Host。
//
// 即使没有插件目录也会向 Host 上报就绪状态，
// 否则 Host 侧永远等不到 runner.ready。
func (r *Runner) LoadPlugins(ctx context.Context) error {
	rpc := r.rpcConn()
	if rpc == nil {
		return fmt.Errorf("Runner 尚未连接 Host")
	}
	discovered := pluginruntime.IteratePluginManifests(
		r.opts.PluginDirs, false, true, r.opts.ForceCompatibility,
		r.opts.HostVersion, r.opts.SDKVersion,
	)
	loaded := []string{}
	failed := map[string]string{}
	for _, d := range discovered {
		if r.opts.PluginTypeFilter != "" && d.Manifest.PluginType != r.opts.PluginTypeFilter {
			continue
		}
		if reason, blocked := r.opts.BlockedPluginReasons[d.Manifest.ID]; blocked {
			failed[d.Manifest.ID] = reason
			continue
		}
		lp := &loadedPlugin{
			ID: d.Manifest.ID, Name: d.Manifest.Name, Version: d.Manifest.Version,
			Type: d.Manifest.PluginType, Dir: d.Path, Manifest: d.Manifest,
			Handlers: map[string]Handler{},
		}
		r.mu.Lock()
		if _, exists := r.plugins[lp.ID]; !exists {
			r.order = append(r.order, lp.ID)
		}
		r.plugins[lp.ID] = lp
		r.mu.Unlock()
		loaded = append(loaded, lp.ID)
	}
	sort.Strings(loaded)
	// 上报就绪状态。
	_, err := rpc.Call(ctx, "runner.ready", "", map[string]any{
		"loaded_plugins":              loaded,
		"failed_plugins":              keys(failed),
		"failed_plugin_reasons":       failed,
		"inactive_plugins":            []string{},
		"explicitly_disabled_plugins": []string{},
	}, 10000)
	if err != nil {
		return fmt.Errorf("上报 Runner 就绪失败: %w", err)
	}
	r.log.Infof("Runner 加载完成: loaded=%d failed=%d", len(loaded), len(failed))
	return nil
}

// keys 返回 map 的键，按字典序排列，保证输出稳定。
func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// RegisterHandler 注册一个组件的执行体（插件初始化时调用）。
//
// 插件尚未加载或 handler 为 nil 时记录告警，不静默丢弃。
func (r *Runner) RegisterHandler(pluginID, componentName string, handler Handler) {
	if handler == nil {
		r.log.Warnf("组件 %s.%s 的 handler 为 nil，已忽略", pluginID, componentName)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.plugins[pluginID]
	if !ok {
		r.log.Warnf("插件 %s 尚未加载，组件 %s 的 handler 注册被忽略", pluginID, componentName)
		return
	}
	p.Handlers[componentName] = handler
}

// RegisterComponents 把某个插件的组件声明批量上报 Host。
func (r *Runner) RegisterComponents(ctx context.Context, pluginID string, components []map[string]any) error {
	rpc := r.rpcConn()
	if rpc == nil {
		return fmt.Errorf("Runner 尚未连接 Host")
	}
	r.mu.RLock()
	p := r.plugins[pluginID]
	r.mu.RUnlock()
	payload := map[string]any{
		"plugin_id":   pluginID,
		"components":  components,
		"plugin_type": "",
	}
	if p != nil {
		payload["plugin_type"] = p.Type
		payload["plugin_version"] = p.Version
		payload["display_name"] = p.Name
	}
	_, err := rpc.Call(ctx, "plugin.register_components", pluginID, payload, 30000)
	return err
}

// registerRunnerMethods 注册 Host → Runner 的 RPC 方法。
func (r *Runner) registerRunnerMethods(rpc *pluginruntime.RPCConn) {
	rpc.RegisterMethod("plugin.emit_event", func(ctx context.Context, env *pluginruntime.Envelope) *pluginruntime.Envelope {
		return r.invokeComponent(ctx, env, "event")
	})
	rpc.RegisterMethod("plugin.invoke_hook", func(ctx context.Context, env *pluginruntime.Envelope) *pluginruntime.Envelope {
		return r.invokeComponent(ctx, env, "hook")
	})
	rpc.RegisterMethod("plugin.invoke_tool", func(ctx context.Context, env *pluginruntime.Envelope) *pluginruntime.Envelope {
		return r.invokeComponent(ctx, env, "tool")
	})
	rpc.RegisterMethod("plugin.health", func(_ context.Context, env *pluginruntime.Envelope) *pluginruntime.Envelope {
		r.mu.RLock()
		loaded := make([]string, 0, len(r.plugins))
		for id := range r.plugins {
			loaded = append(loaded, id)
		}
		started := r.started
		r.mu.RUnlock()
		sort.Strings(loaded)
		uptime := int64(0)
		if !started.IsZero() {
			uptime = time.Since(started).Milliseconds()
		}
		return env.MakeResponse(map[string]any{
			"healthy": true, "loaded_plugins": loaded, "uptime_ms": uptime,
		}, nil)
	})
	rpc.RegisterMethod("plugin.shutdown", func(_ context.Context, env *pluginruntime.Envelope) *pluginruntime.Envelope {
		r.log.Infof("收到 Host 关停通知: %v", env.Payload["reason"])
		// 延迟关闭：先让本次响应写回 Host，再断开连接。
		go func() {
			time.Sleep(50 * time.Millisecond)
			r.requestStop("host_shutdown")
		}()
		return env.MakeResponse(map[string]any{"ok": true}, nil)
	})
	rpc.RegisterMethod("plugin.config_updated", func(_ context.Context, env *pluginruntime.Envelope) *pluginruntime.Envelope {
		r.log.Debugf("收到配置变更通知: scope=%v", env.Payload["config_scope"])
		return env.MakeResponse(map[string]any{"ok": true}, nil)
	})
}

// invokeComponent 是 Host 调用的统一入口。
func (r *Runner) invokeComponent(ctx context.Context, env *pluginruntime.Envelope, kind string) *pluginruntime.Envelope {
	if env == nil {
		return nil
	}
	componentName, ok := env.Payload["component_name"].(string)
	if !ok || componentName == "" {
		return env.MakeErrorResponse(pluginruntime.CodeBadPayload, "缺少 component_name", nil)
	}
	args := map[string]any{}
	if raw, exists := env.Payload["args"]; exists && raw != nil {
		typed, ok := raw.(map[string]any)
		if !ok {
			return env.MakeErrorResponse(pluginruntime.CodeBadPayload, "args 必须是对象", nil)
		}
		args = typed
	}
	r.mu.RLock()
	p := r.plugins[env.PluginID]
	var handler Handler
	if p != nil {
		// 必须在持锁期间取出 handler：RegisterHandler 会并发写同一张 map，
		// 无锁读取会触发 data race（map 并发读写甚至会直接 panic）。
		handler = p.Handlers[componentName]
	}
	r.mu.RUnlock()
	if p == nil {
		return env.MakeErrorResponse(pluginruntime.CodePluginNotFound, "插件未加载: "+env.PluginID, nil)
	}
	if handler == nil {
		return env.MakeErrorResponse(pluginruntime.CodePluginNotFound,
			fmt.Sprintf("组件未注册: %s.%s (%s)", env.PluginID, componentName, kind), nil)
	}
	result, err := handler(ctx, args)
	if err != nil {
		return env.MakeErrorResponse(pluginruntime.CodeUnknown, err.Error(), nil)
	}
	if result == nil {
		result = map[string]any{"success": true}
	}
	return env.MakeResponse(result, nil)
}

// SendLog 批量上报日志到 Host。
func (r *Runner) SendLog(entries []map[string]any) {
	rpc := r.rpcConn()
	if rpc == nil || len(entries) == 0 {
		return
	}
	if err := rpc.Notify("runner.log_batch", "", map[string]any{"entries": entries}); err != nil {
		r.log.Warnf("上报日志批次失败: %v", err)
	}
}

// Run 是 Runner 完整主循环：连接、加载、等待关停。
func (r *Runner) Run(ctx context.Context) error {
	if err := r.Connect(ctx); err != nil {
		return err
	}
	if err := r.LoadPlugins(ctx); err != nil {
		r.Close()
		return err
	}
	// 阻塞直至 ctx 取消、Host 请求关停或显式 Stop。
	select {
	case <-ctx.Done():
	case <-r.done:
	}
	if rpc := r.rpcConn(); rpc != nil {
		_ = rpc.Notify("runner.shutdown", "", map[string]any{"reason": "ctx_done"})
	}
	r.Close()
	return nil
}

// Stop 请求 Runner 退出并关闭与 Host 的连接。
//
// 可重复调用：第二次及之后的调用是空操作，不会 panic。
func (r *Runner) Stop(reason string) error {
	r.requestStop(reason)
	return nil
}

// requestStop 关闭 done 并释放 RPC 连接（幂等）。
func (r *Runner) requestStop(reason string) {
	r.stopOnce.Do(func() {
		close(r.done)
		r.mu.Lock()
		rpc := r.rpc
		r.rpc = nil
		r.mu.Unlock()
		if rpc != nil {
			rpc.Close()
		}
		r.log.Infof("Runner 已停止: %s", reason)
	})
}

// Close 关闭 Runner 与 Host 的连接（幂等）。
func (r *Runner) Close() {
	r.requestStop("closed")
}

// Done 返回 Runner 退出信号通道。
func (r *Runner) Done() <-chan struct{} {
	return r.done
}

// 校验插件目录布局（对应 plugin_paths 的一次性检查，便于 CLI 诊断）。
// ValidatePluginDir 返回 manifest 与目录内的 entry 文件路径。
//
// 第二个返回值是**入口文件路径列表**（不是错误列表）——
// 之前这里算出了 entries 却把它丢掉、返回了错误列表，
// 与函数自己的注释完全不符，调用方拿到的「入口文件」其实是错误信息。
func ValidatePluginDir(dir, hostVersion, sdkVersion string, forceCompat bool) (*pluginruntime.PluginManifest, []string, error) {
	manifest, errs, _ := pluginruntime.LoadManifestFromPath(dir, hostVersion, sdkVersion, forceCompat, false, false)
	if manifest == nil {
		return nil, nil, fmt.Errorf("插件目录无效: %s", strings.Join(errs, "; "))
	}
	entries := []string{}
	for _, name := range []string{"plugin.py", "main.go", "webui.json"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			entries = append(entries, p)
		}
	}
	return manifest, entries, nil
}
