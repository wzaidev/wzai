package main

// core 子命令：把原 cmd/maisaka 的命令行入口合并进统一的 wzai 二进制。
//
//	wzai core run [--instance-dir DIR]   启动主程序
//	wzai core version                   打印版本
//	wzai core config init               生成默认配置文件
//	wzai core config validate           校验配置文件
//	wzai core db migrate                初始化/迁移数据库
//	wzai core plugin list               列出已发现插件
//	wzai core help                      显示 core 帮助
//
// 子命令行为与原 maisaka 入口保持一致（版本输出、帮助文本、退出码、
// 退出码 42 重启语义、--instance-dir 设置 WZAI_INSTANCE_DIR）。

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wzai/wzai/internal/accounts"
	"github.com/wzai/wzai/internal/app"
	"github.com/wzai/wzai/internal/common/logger"
	"github.com/wzai/wzai/internal/config"
	"github.com/wzai/wzai/internal/db"
	"github.com/wzai/wzai/internal/paths"
	pluginruntime "github.com/wzai/wzai/internal/plugin/runtime"
)

// restartExitCode 对应 Python 版 RESTART_EXIT_CODE。
const restartExitCode = 42

// coreSystemRun 是 core run 实际启动系统的入口；抽成变量便于测试重启/错误分支。
var coreSystemRun = func() error {
	system := app.New()
	return system.Run(context.Background())
}

// coreSelfRestart 重新拉起自身；抽成变量便于测试退出码 42 语义。
var coreSelfRestart = selfRestart

// coreBinaryName 返回帮助/用法里展示的 core 命令前缀。
func coreBinaryName() string {
	return binaryName() + " core"
}

// runCore 处理 `wzai core ...` 子命令。
func runCore(args []string) int {
	// 支持 core 级前置选项：wzai core [--instance-dir DIR] <command>
	i := 0
parseFlags:
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		a := args[i]
		switch {
		case a == "--instance-dir":
			if i+1 >= len(args) {
				fmt.Fprintf(os.Stderr, "选项 --instance-dir 需要一个目录参数\n")
				return 2
			}
			if err := setInstanceDir(args[i+1]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			i += 2
		case strings.HasPrefix(a, "--instance-dir="):
			if err := setInstanceDir(strings.TrimPrefix(a, "--instance-dir=")); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			i++
		default:
			// 交给子命令分派处理（例如 -h / 未知选项）。
			break parseFlags
		}
	}
	args = args[i:]

	if len(args) == 0 {
		coreUsage()
		return 0
	}
	switch args[0] {
	case "run":
		return cmdCoreRun(args[1:])
	case "version", "--version", "-v":
		fmt.Printf("wzai %s (%s)\n", app.Version, app.GoVersion())
		return 0
	case "config":
		return cmdCoreConfig(args[1:])
	case "db":
		return cmdCoreDB(args[1:])
	case "auth":
		return cmdCoreAuth(args[1:])
	case "plugin":
		return cmdCorePlugin(args[1:])
	case "help", "--help", "-h":
		coreUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", args[0])
		coreUsage()
		return 2
	}
}

// setInstanceDir 设置实例目录环境变量（空值视为未指定，与 flag 默认值一致）。
func setInstanceDir(dir string) error {
	if dir == "" {
		return nil
	}
	return os.Setenv(paths.InstanceDirectoryEnv, dir)
}

func coreUsage() {
	name := coreBinaryName()
	fmt.Printf(`wzai core —— wzai agent 内核命令

用法:
  %s run [--instance-dir DIR]      启动主程序
  %s version                       显示版本
  %s config init                   生成默认配置
  %s config validate               校验配置
  %s db migrate                    初始化/迁移数据库
  %s auth bootstrap-root --username NAME --password-stdin
                                   创建或更新本地 root 账号（密码从 stdin 读取一行）
  %s plugin list                   列出插件
  %s help                          显示本帮助

说明:
  --instance-dir DIR 可放在 run 之后，也可作为 core 级前置选项。
`, name, name, name, name, name, name, name, name)
}

// cmdCoreRun 启动 core 主系统。
func cmdCoreRun(args []string) int {
	// 支持 `core --instance-dir DIR run` 与 `core run --instance-dir DIR`。
	// 前置形式已由 runCore 解析；这里再处理 run 自身的标志（保持与 maisaka 一致）。
	fs := flag.NewFlagSet("core run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	instanceDir := fs.String("instance-dir", "", "实例目录（覆盖 WZAI_INSTANCE_DIR）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := setInstanceDir(*instanceDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	err := coreSystemRun()
	switch {
	case err == nil:
		return 0
	case errors.Is(err, app.ErrRestartRequested):
		fmt.Println("检测到重启请求，退出码 42")
		if restartErr := coreSelfRestart(); restartErr != nil {
			fmt.Fprintf(os.Stderr, "重启失败: %v\n", restartErr)
			return 1
		}
		return restartExitCode
	default:
		fmt.Fprintf(os.Stderr, "运行失败: %v\n", err)
		return 1
	}
}

// selfRestart 以相同参数重新拉起自身（对应 Runner 的退出码 42 重启语义）。
func selfRestart() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Start()
}

// cmdCoreConfig 处理配置子命令。
func cmdCoreConfig(args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "用法: %s config <init|validate>\n", coreBinaryName())
		return 2
	}
	manager := config.NewManager()
	switch args[0] {
	case "init":
		cfg, err := manager.Load()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := manager.Save(cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("配置已就绪: %s\n", manager.BotPath())
		fmt.Printf("模型配置: %s\n", manager.ModelPath())
		return 0
	case "validate":
		if _, err := manager.Load(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("配置校验通过")
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", args[0])
		return 2
	}
}

// cmdCoreDB 处理数据库子命令。
func cmdCoreDB(args []string) int {
	if len(args) == 0 || args[0] != "migrate" {
		fmt.Fprintf(os.Stderr, "用法: %s db migrate\n", coreBinaryName())
		return 2
	}
	if err := logger.Initialize(logger.Options{ConsoleLevel: logger.LevelInfo, FileLevel: logger.LevelWarning}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfgManager := config.NewManager()
	cfg, err := cfgManager.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := db.Configure(db.OptionsFromConfig(cfg.Database)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	gdb, err := db.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	tables := make([]string, 0)
	for _, model := range db.AllModels() {
		name := fmt.Sprintf("%T", model)
		tables = append(tables, name)
	}
	var count int64
	_ = gdb.Table("mai_messages").Count(&count)
	fmt.Printf("数据库已就绪: %s（表 %d 个，历史消息 %d 条）\n", db.Path(), len(tables), count)
	_ = db.Close()
	return 0
}

// cmdCoreAuth 处理账号/认证子命令。
func cmdCoreAuth(args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "用法: %s auth bootstrap-root --username <name> --password-stdin\n", coreBinaryName())
		return 2
	}
	switch args[0] {
	case "bootstrap-root":
		return cmdCoreAuthBootstrapRoot(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "未知 auth 子命令: %s\n", args[0])
		fmt.Fprintf(os.Stderr, "用法: %s auth bootstrap-root --username <name> --password-stdin\n", coreBinaryName())
		return 2
	}
}

// cmdCoreAuthBootstrapRoot 加载配置、打开数据库并创建/更新 root 账号。
// 密码只从 stdin 读取（--password-stdin），避免出现在命令行参数/进程表中。
func cmdCoreAuthBootstrapRoot(args []string) int {
	fs := flag.NewFlagSet("core auth bootstrap-root", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	username := fs.String("username", "root", "root 账号用户名")
	passwordStdin := fs.Bool("password-stdin", false, "从 stdin 读取一行密码")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*username) == "" {
		fmt.Fprintln(os.Stderr, "错误: --username 不能为空")
		return 2
	}
	if !*passwordStdin {
		fmt.Fprintln(os.Stderr, "错误: 必须指定 --password-stdin 从标准输入提供密码")
		return 2
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		fmt.Fprintf(os.Stderr, "错误: 读取密码失败: %v\n", err)
		return 1
	}
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		fmt.Fprintln(os.Stderr, "错误: 密码不能为空")
		return 1
	}
	if err := logger.Initialize(logger.Options{ConsoleLevel: logger.LevelWarning, FileLevel: logger.LevelWarning}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfgManager := config.NewManager()
	cfg, err := cfgManager.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := db.Configure(db.OptionsFromConfig(cfg.Database)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	gdb, err := db.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = db.Close() }()
	svc, err := accounts.New(gdb, paths.Data())
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化账号服务失败: %v\n", err)
		return 1
	}
	u, err := svc.BootstrapRoot(*username, password)
	if err != nil {
		fmt.Fprintf(os.Stderr, "创建/更新 root 账号失败: %v\n", err)
		return 1
	}
	fmt.Printf("root 账号已就绪: %s (id=%d, database=%s)\n", u.Username, u.ID, db.Backend())
	return 0
}

// cmdCorePlugin 处理插件子命令。
func cmdCorePlugin(args []string) int {
	if len(args) == 0 || args[0] != "list" {
		fmt.Fprintf(os.Stderr, "用法: %s plugin list\n", coreBinaryName())
		return 2
	}
	if err := logger.Initialize(logger.Options{ConsoleLevel: logger.LevelWarning, FileLevel: logger.LevelWarning}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfgManager := config.NewManager()
	cfg, err := cfgManager.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	manager := pluginruntime.NewPluginRuntimeManager(paths.InstanceRoot())
	found := manager.DiscoverPlugins(app.Version, "2.20.0", cfg.Debug.ForcePluginCompatibility)
	if len(found) == 0 {
		fmt.Printf("没有发现插件（搜索目录: %s）\n", filepath.Join(paths.Data(), "plugins"))
		return 0
	}
	for _, p := range found {
		if p.Manifest != nil {
			fmt.Printf("%-32s %-10s %s\n", p.Manifest.ID, p.Manifest.Version, p.Manifest.Name)
		} else {
			fmt.Printf("%-32s (清单无效)\n", filepath.Base(p.Path))
		}
	}
	return 0
}
