// wzai is the unified single-binary entry point.
//
// Without arguments (or with unknown arguments) it starts the embeddable
// Bot + Human Agent host via wzai.Start. Core maintenance commands live under
// the `core` subcommand; see core.go.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/internal/app"
	humanagent "github.com/wzai/wzai/pkg/agent"

	// builtin adapters (blank imports register them)
	_ "github.com/wzai/wzai/adapter/gooq"
	_ "github.com/wzai/wzai/adapter/onebotv11"
	_ "github.com/wzai/wzai/adapter/stdin"

	// builtin plugins
	// 注意：human 与 chat 都会回复消息，默认只启用 human（aperson agent 内核）。
	// 如需 wzai 原生 chat 引擎，请改为启用 pluginchat 并禁用 human。
	pluginauth "github.com/wzai/wzai/plugin/auth"
	pluginhelp "github.com/wzai/wzai/plugin/help"
	pluginhuman "github.com/wzai/wzai/plugin/human"
	pluginsystem "github.com/wzai/wzai/plugin/system"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run dispatches the unified CLI. host is injected for testability so tests can
// exercise the default/unknown-argument path without starting the real host.
func run(args []string) int {
	return runWith(args, runHost)
}

func runWith(args []string, host func() int) int {
	if len(args) == 0 {
		return host()
	}
	switch args[0] {
	case "core":
		return runCore(args[1:])
	case "version", "--version", "-v":
		fmt.Printf("wzai %s (%s)\n", app.Version, app.GoVersion())
		return 0
	case "help", "--help", "-h":
		usage()
		return 0
	default:
		// 兼容旧行为：未识别的顶层参数仍按默认启动宿主（Bot + Human Agent）。
		return host()
	}
}

// hostRuntime 是 runHost 依赖的最小运行时接口，便于测试注入假宿主。
type hostRuntime interface {
	GetService(name string) (any, bool)
	Stop(reason string)
	Done() <-chan struct{}
}

// prepareHostInstanceEnv 在宿主任何组件首次解析 paths 之前，按 wzai.yaml 的
// plugin_configs.human.instance_dir 写入 WZAI_INSTANCE_DIR（默认当前部署目录）。
// 否则 WebUI 认证等早期初始化会按可执行文件目录解析实例根，导致账号库与
// Human Agent 读到不同目录。
func prepareHostInstanceEnv(cwd string) {
	if strings.TrimSpace(os.Getenv("WZAI_INSTANCE_DIR")) != "" || strings.TrimSpace(os.Getenv("MAIBOT_INSTANCE_DIR")) != "" {
		return
	}
	dir := "."
	if cfg, err := wzai.LoadConfig(cwd); err == nil && cfg != nil {
		if pc, ok := cfg.PluginConfigs["human"].(map[string]any); ok {
			if v, ok := pc["instance_dir"].(string); ok && strings.TrimSpace(v) != "" {
				dir = strings.TrimSpace(v)
			}
		}
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	if abs, err := filepath.Abs(dir); err == nil {
		_ = os.Setenv("WZAI_INSTANCE_DIR", abs)
	}
}

// startHost 启动真实宿主；测试中替换为返回假宿主的函数。
var startHost = func(cwd string, onRestart func(reason string)) (hostRuntime, error) {
	prepareHostInstanceEnv(cwd)
	return wzai.Start(wzai.Options{
		CWD: cwd,
		BuiltinPlugins: []wzai.Plugin{
			pluginsystem.Plugin,
			pluginhelp.Plugin,
			pluginhuman.Plugin,
			pluginauth.Plugin,
		},
		OnRestart: onRestart,
	})
}

// hostSelfRestart 重新拉起宿主进程；与 core 子命令复用同一 selfRestart 实现，
// 测试中可替换以验证退出码 42 语义。
var hostSelfRestart = selfRestart

// validateHumanService 校验 human 核心服务存在且运行中。
func validateHumanService(getService func(name string) (any, bool)) error {
	svc, ok := getService(wzai.HumanPluginName)
	if !ok || svc == nil {
		return fmt.Errorf("human 核心插件未启动：未注册 human 服务（请检查启动日志；纯核心模式请使用 `wzai core run`）")
	}
	stats, ok := svc.(interface {
		Status() humanagent.Status
	})
	if !ok {
		return fmt.Errorf("human 核心服务类型异常: %T", svc)
	}
	st := stats.Status()
	if !st.Running {
		return fmt.Errorf("human 核心插件未运行（instance=%s，请检查 agent 内核启动日志）", st.Instance)
	}
	return nil
}

// runHost 启动 Bot + Human Agent 宿主（保持原有 wzai.Start 行为与插件注册）。
func runHost() int {
	cwd, _ := os.Getwd()
	restartCh := make(chan string, 1)

	rt, err := startHost(cwd, func(reason string) {
		select {
		case restartCh <- reason:
		default:
		}
	})
	if err != nil {
		slog.Error("start failed", "err", err)
		return 1
	}

	if err := validateHumanService(rt.GetService); err != nil {
		slog.Error("human core plugin unavailable", "err", err)
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		rt.Stop("human unavailable")
		return 1
	}

	slog.Info("wzai started", "cwd", cwd)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	select {
	case <-sig:
		fmt.Println()
		rt.Stop("signal")
	case <-restartCh:
		slog.Info("restart requested, stopping host")
		rt.Stop("restart")
		if restartErr := hostSelfRestart(); restartErr != nil {
			fmt.Fprintf(os.Stderr, "重启失败: %v\n", restartErr)
			return 1
		}
		return restartExitCode
	case <-rt.Done():
		return 0
	}
	<-rt.Done()
	return 0
}

// binaryName 返回当前可执行文件名，帮助文本与实际用法保持一致。
func binaryName() string {
	name := filepath.Base(os.Args[0])
	if name == "" || name == "." || name == string(filepath.Separator) {
		return "wzai"
	}
	return name
}

func usage() {
	name := binaryName()
	fmt.Printf(`wzai —— LLM 驱动的交互式数字生命

用法:
  %s                              启动 Bot + Human Agent（默认）
  %s version                      显示版本
  %s core run [--instance-dir DIR] 启动 core 主程序
  %s core version                 显示 core 版本
  %s core config init             生成默认配置
  %s core config validate         校验配置
  %s core db migrate              初始化/迁移数据库
  %s core plugin list             列出插件
  %s core help                    显示 core 帮助
  %s help                         显示本帮助

说明:
  无参数或未知参数时默认启动 Bot + Human Agent。
  core 子命令支持全局 --instance-dir DIR（也可放在 run 之后）。
`, name, name, name, name, name, name, name, name, name, name)
}
