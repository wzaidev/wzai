// Command maisaka 是 wzai agent 内核的命令行入口。
//
// 对应 Python：bot.py（入口）+ src/cli/tool.py（子命令）。
//
//	maisaka run                 启动主程序（Runner + Worker 合并为单进程）
//	maisaka version             打印版本
//	maisaka config init         生成默认配置文件
//	maisaka config validate     校验配置文件
//	maisaka db migrate          初始化/迁移数据库
//	maisaka plugin list         列出已发现插件
//
// 帮助文本里显示的是**实际可执行文件名**，所以同一个二进制被装成别的名字时
// 帮助依然与真实用法一致。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/maibot/maibot/internal/app"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// restartExitCode 对应 Python 版 RESTART_EXIT_CODE。
const restartExitCode = 42

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		args = []string{"run"}
	}
	switch args[0] {
	case "run":
		return cmdRun(args[1:])
	case "version", "--version", "-v":
		fmt.Printf("wzai %s (%s)\n", app.Version, app.GoVersion())
		return 0
	case "config":
		return cmdConfig(args[1:])
	case "db":
		return cmdDB(args[1:])
	case "plugin":
		return cmdPlugin(args[1:])
	case "help", "--help", "-h":
		usage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", args[0])
		usage()
		return 2
	}
}

// binaryName 返回当前可执行文件名。
//
// 帮助文本用**实际名字**而不是写死一个 —— 同一份代码会被装成不同的可执行名
// （根模块保留着历史入口），写死名字会让帮助与真实用法对不上。
func binaryName() string {
	name := filepath.Base(os.Args[0])
	if name == "" || name == "." || name == string(filepath.Separator) {
		return "maisaka"
	}
	return name
}

func usage() {
	name := binaryName()
	fmt.Printf(`wzai —— LLM 驱动的交互式数字生命

用法:
  %s run [--instance-dir DIR]     启动主程序
  %s version                      显示版本
  %s config init                  生成默认配置
  %s config validate              校验配置
  %s db migrate                   初始化/迁移数据库
  %s plugin list                  列出插件
`, name, name, name, name, name, name)
}

// cmdRun 启动主系统。
func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	instanceDir := fs.String("instance-dir", "", "实例目录（覆盖 WZAI_INSTANCE_DIR）")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *instanceDir != "" {
		if err := os.Setenv(paths.InstanceDirectoryEnv, *instanceDir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}

	ctx := context.Background()
	system := app.New()
	err := system.Run(ctx)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, app.ErrRestartRequested):
		fmt.Println("检测到重启请求，退出码 42")
		if restartErr := selfRestart(); restartErr != nil {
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

// cmdConfig 处理配置子命令。
func cmdConfig(args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "用法: %s config <init|validate>\n", binaryName())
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

// cmdDB 处理数据库子命令。
func cmdDB(args []string) int {
	if len(args) == 0 || args[0] != "migrate" {
		fmt.Fprintf(os.Stderr, "用法: %s db migrate\n", binaryName())
		return 2
	}
	if err := logger.Initialize(logger.Options{ConsoleLevel: logger.LevelInfo, FileLevel: logger.LevelWarning}); err != nil {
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

// cmdPlugin 处理插件子命令。
func cmdPlugin(args []string) int {
	if len(args) == 0 || args[0] != "list" {
		fmt.Fprintf(os.Stderr, "用法: %s plugin list\n", binaryName())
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
