// wzai is the CLI entry point and embeddable framework surface.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/wzai/wzai"

	// builtin adapters (blank imports register them)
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
	cwd, _ := os.Getwd()

	rt, err := wzai.Start(wzai.Options{
		CWD: cwd,
		BuiltinPlugins: []wzai.Plugin{
			pluginsystem.Plugin,
			pluginhelp.Plugin,
			pluginhuman.Plugin,
			pluginauth.Plugin,
		},
		OnRestart: func(reason string) {
			slog.Info("restart requested", "reason", reason)
		},
	})
	if err != nil {
		slog.Error("start failed", "err", err)
		os.Exit(1)
	}

	slog.Info("wzai started", "cwd", cwd)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sig:
		fmt.Println()
		rt.Stop("signal")
	case <-rt.Done():
		return
	}
	<-rt.Done()
}
