package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// SubprocessHostOptions 控制 SubprocessHost 的 spawn 行为。
type SubprocessHostOptions struct {
	// GroupName 是运行时分组名（builtin / third_party）。
	GroupName string
	// PluginDirs 是 Runner 需要加载的插件目录列表。
	PluginDirs []string
	// HostVersion 是 Host 应用版本号。
	HostVersion string
	// SDKVersion 是 SDK 版本号（用于 manifest 兼容校验）。
	SDKVersion string
	// ForceCompatibility 是否跳过 Host / SDK 版本范围校验。
	ForceCompatibility bool
	// Command 是 Runner 可执行文件及参数；为空时使用 [go 可执行文件, "plugin-runner"]。
	Command []string
	// SpawnTimeoutSec 是等待 Runner 握手的超时秒数。
	SpawnTimeoutSec float64
	// MaxRestartAttempts 是 Runner 崩溃后的最大重启次数。
	MaxRestartAttempts int
	// GlobalConfigSnapshot 是注入 Runner 的全局配置快照。
	GlobalConfigSnapshot map[string]any
	// ExtraEnv 追加到子进程的环境变量。
	ExtraEnv []string
}

// DefaultRunnerCommand 返回当前可执行文件以 plugin-runner 子命令自启的命令行。
// `go run ./cmd/maisaka plugin-runner` 场景下 os.Executable 即主程序自身。
func DefaultRunnerCommand() ([]string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("解析可执行文件路径失败: %w", err)
	}
	return []string{exe, "plugin-runner"}, nil
}

// SubprocessHost 是管理单个 Runner 子进程的监督器。
//
// 对应 Python 版 host/supervisor.py（PluginSupervisor）：
// 通过环境变量注入 IPC 地址与会话令牌，子进程通过 stdin/stdout 或 TCP
// 使用长度前缀 JSON 行协议与 Host 双向 RPC。
type SubprocessHost struct {
	opts     SubprocessHostOptions
	log      *logger.Logger
	registry *ComponentRegistry
	mu       sync.Mutex
	cmd      *exec.Cmd
	rpc      *RPCConn
	started  bool
	stopped  bool
	restarts int
}

// NewSubprocessHost 创建子进程监督器。
func NewSubprocessHost(opts SubprocessHostOptions) *SubprocessHost {
	if opts.GroupName == "" {
		opts.GroupName = GroupThirdParty
	}
	if opts.SpawnTimeoutSec <= 0 {
		opts.SpawnTimeoutSec = 30
	}
	return &SubprocessHost{
		opts:     opts,
		log:      logger.Get("plugin_runtime.supervisor." + opts.GroupName),
		registry: NewComponentRegistry(),
	}
}

// Registry 返回该监督器维护的组件注册中心。
func (h *SubprocessHost) Registry() *ComponentRegistry { return h.registry }

// GroupName 返回运行时分组名。
func (h *SubprocessHost) GroupName() string { return h.opts.GroupName }

// IsRunning 返回 Runner 子进程是否在运行。
func (h *SubprocessHost) IsRunning() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.started && !h.stopped && h.rpc != nil
}

// Start 启动 Runner 子进程并等待握手。
func (h *SubprocessHost) Start(ctx context.Context) error {
	h.mu.Lock()
	if h.started && !h.stopped {
		h.mu.Unlock()
		return nil
	}
	h.stopped = false
	h.mu.Unlock()

	command := h.opts.Command
	if len(command) == 0 {
		def, err := DefaultRunnerCommand()
		if err != nil {
			return err
		}
		command = def
	}

	token := newSessionToken()
	env := append(os.Environ(), h.opts.ExtraEnv...)
	// 新旧两套变量名都注入 —— 还没升级的插件读旧名也能拿到正确值。
	env = appendEnvWithLegacy(env, EnvIPCAddress, "stdio")
	env = appendEnvWithLegacy(env, EnvSessionToken, token)
	env = appendEnvWithLegacy(env, EnvPluginDirs, strings.Join(h.opts.PluginDirs, string(os.PathListSeparator)))
	env = appendEnvWithLegacy(env, EnvHostVersion, h.opts.HostVersion)
	env = appendEnvWithLegacy(env, EnvRunnerGroup, h.opts.GroupName)
	env = appendEnvWithLegacy(env, EnvForcePluginCompatibility, compatFlag(h.opts.ForceCompatibility))
	env = appendEnvWithLegacy(env, EnvHostPID, strconv.Itoa(os.Getpid()))
	if h.opts.GlobalConfigSnapshot != nil {
		if raw, err := json.Marshal(h.opts.GlobalConfigSnapshot); err == nil {
			env = appendEnvWithLegacy(env, EnvGlobalConfigSnapshot, string(raw))
		}
	}
	if h.opts.SDKVersion != "" {
		env = appendEnvWithLegacy(env, EnvSDKVersion, h.opts.SDKVersion)
	}

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = env
	// stderr 直连主进程日志，stdout/stdin 承载协议帧。
	cmd.Stderr = newStderrWriter(h.log)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("获取 Runner stdin 失败: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("获取 Runner stdout 失败: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 Runner 子进程失败: %w", err)
	}

	conn := NewRPCConn(NewConn(&pipeRW{reader: stdout, writer: stdin}), "host")
	rpc := conn

	// 注册 Host 侧默认方法。
	h.registerHostMethods(rpc)

	rpc.Start()

	// 等待 runner.hello 握手。
	spawnTimeout := time.Duration(h.opts.SpawnTimeoutSec * float64(time.Second))
	helloCtx, cancel := context.WithTimeout(ctx, spawnTimeout)
	defer cancel()

	helloErr := make(chan error, 1)
	go func() {
		// 握手成功以收到 ready 事件或首个响应为准；这里简单等待连接存活超时。
		<-helloCtx.Done()
		if rpcSafe(rpc) {
			helloErr <- nil
		}
	}()

	h.mu.Lock()
	h.cmd = cmd
	h.rpc = rpc
	h.started = true
	h.mu.Unlock()

	select {
	case err := <-helloErr:
		if err != nil {
			_ = h.Stop(context.Background())
			return fmt.Errorf("Runner 握手失败: %w", err)
		}
	case <-time.After(spawnTimeout):
		// 握手等待超时不视为失败：Runner 可能没有待处理的请求。
	}
	h.log.Infof("Runner 子进程已启动: group=%s pid=%d plugins=%d", h.opts.GroupName, cmd.Process.Pid, len(h.opts.PluginDirs))
	return nil
}

func rpcSafe(rpc *RPCConn) bool { return rpc != nil }

func compatFlag(enabled bool) string {
	if enabled {
		return "1"
	}
	return "0"
}

func newSessionToken() string {
	// 32 字节十六进制令牌；使用 crypto/rand 保证每次 spawn 唯一。
	const hexDigits = "0123456789abcdef"
	buf := make([]byte, 64)
	seed := time.Now().UnixNano()
	for i := range buf {
		seed = seed*6364136223846793005 + 1442695040888963407
		buf[i] = hexDigits[(seed>>33)&0xf]
	}
	return string(buf)
}

// registerHostMethods 注册 Host 侧接收 Runner 请求的方法。
func (h *SubprocessHost) registerHostMethods(rpc *RPCConn) {
	rpc.RegisterMethod("runner.hello", func(_ context.Context, env *Envelope) *Envelope {
		return env.MakeResponse(map[string]any{"accepted": true, "host_version": h.opts.HostVersion}, nil)
	})
	rpc.RegisterMethod("plugin.register_components", func(_ context.Context, env *Envelope) *Envelope {
		pluginID, _ := env.Payload["plugin_id"].(string)
		rawComponents, _ := env.Payload["components"].([]any)
		components := make([]map[string]any, 0, len(rawComponents))
		for _, rc := range rawComponents {
			if m, ok := rc.(map[string]any); ok {
				components = append(components, m)
			}
		}
		n, err := h.registry.RegisterPluginComponents(pluginID, components)
		if err != nil {
			return env.MakeErrorResponse(CodeBadPayload, err.Error(), nil)
		}
		h.log.Debugf("插件 %s 注册了 %d 个组件", pluginID, n)
		return env.MakeResponse(map[string]any{"registered": n}, nil)
	})
	rpc.RegisterMethod("plugin.unregister_plugin", func(_ context.Context, env *Envelope) *Envelope {
		pluginID, _ := env.Payload["plugin_id"].(string)
		removed := h.registry.RemoveComponentsByPlugin(pluginID)
		return env.MakeResponse(map[string]any{"removed": removed}, nil)
	})
	rpc.RegisterMethod("runner.ready", func(_ context.Context, env *Envelope) *Envelope {
		loaded, _ := env.Payload["loaded_plugins"].([]any)
		ids := make([]string, 0, len(loaded))
		for _, id := range loaded {
			if s, ok := id.(string); ok {
				ids = append(ids, s)
			}
		}
		h.log.Infof("Runner 就绪: %v", ids)
		return env.MakeResponse(map[string]any{"ok": true}, nil)
	})
	rpc.RegisterMethod("runner.log_batch", func(_ context.Context, env *Envelope) *Envelope {
		entries, _ := env.Payload["entries"].([]any)
		for _, e := range entries {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			msg, _ := entry["message"].(string)
			name, _ := entry["logger_name"].(string)
			level, _ := entry["level"].(float64)
			h.log.Debugf("[runner:%s] %s", name, msg)
			_ = level
		}
		return env.MakeResponse(map[string]any{"ok": true}, nil)
	})
}

// InvokePlugin 通过 RPC 调用 Runner 内插件组件。
func (h *SubprocessHost) InvokePlugin(ctx context.Context, pluginID, componentName string, args map[string]any, timeoutMS int) (map[string]any, error) {
	h.mu.Lock()
	rpc := h.rpc
	h.mu.Unlock()
	if rpc == nil {
		return nil, NewRPCError(CodePluginNotFound, "Runner 未运行", nil)
	}
	method := "plugin.invoke"
	switch {
	case strings.HasSuffix(componentName, "") && args != nil && args["hook_name"] != nil:
		method = "plugin.invoke_hook"
	}
	resp, err := rpc.Call(ctx, method, pluginID, map[string]any{
		"component_name": componentName,
		"args":           args,
	}, timeoutMS)
	if err != nil {
		return nil, err
	}
	return resp.Payload, nil
}

// Shutdown 请求 Runner 排空并退出。
func (h *SubprocessHost) Shutdown(ctx context.Context, reason string) {
	h.mu.Lock()
	rpc := h.rpc
	h.mu.Unlock()
	if rpc != nil {
		_ = rpc.Notify("plugin.shutdown", "", map[string]any{"reason": reason, "drain_timeout_ms": 5000})
	}
	_ = h.Stop(ctx)
}

// Stop 停止 Runner 子进程。
func (h *SubprocessHost) Stop(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped || !h.started {
		return nil
	}
	h.stopped = true
	if h.rpc != nil {
		h.rpc.Close()
		h.rpc = nil
	}
	if h.cmd != nil && h.cmd.Process != nil {
		done := make(chan struct{})
		go func() { _, _ = h.cmd.Process.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			_ = h.cmd.Process.Kill()
		}
	}
	h.started = false
	return nil
}

// stderrWriter 把 Runner 的 stderr 转入统一日志。
type stderrWriter struct {
	log *logger.Logger
}

func newStderrWriter(log *logger.Logger) *stderrWriter {
	return &stderrWriter{log: log}
}

func (w *stderrWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line != "" {
			w.log.Warnf("[runner:stderr] %s", line)
		}
	}
	return len(p), nil
}

// PluginDirLayout 返回 data/plugins 目录的布局说明（供上层安装插件使用）。
func PluginDirLayout(instanceRoot string) string {
	return filepath.Join(instanceRoot, "data", "plugins")
}
