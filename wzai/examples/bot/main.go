// Example wzai bot app.
package main

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/wzai/wzai"

	_ "github.com/wzai/wzai/adapter/onebotv11"
	_ "github.com/wzai/wzai/adapter/stdin"

	pluginauth "github.com/wzai/wzai/plugin/auth"
	pluginhelp "github.com/wzai/wzai/plugin/help"
	pluginhuman "github.com/wzai/wzai/plugin/human"
	pluginsystem "github.com/wzai/wzai/plugin/system"
)

func main() {
	cwd, _ := os.Getwd()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	rt, err := wzai.Start(wzai.Options{
		CWD:    cwd,
		Logger: logger,
		BuiltinPlugins: []wzai.Plugin{
			pluginsystem.Plugin,
			pluginhelp.Plugin,
			pluginhuman.Plugin,
			pluginauth.Plugin,
		},
		OnRestart: func(reason string) {
			// The marker is written; a supervisor (systemd/pm2/the host app)
			// restarts the process. Without one, we simply exit cleanly.
			logger.Info("restart requested", "reason", reason)
		},
	})
	if err != nil {
		logger.Error("start failed", "err", err)
		os.Exit(1)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sig:
		rt.Stop("signal")
	case <-rt.Done():
		// An adapter asked to stop (console EOF) or Stop was called elsewhere.
	}
	<-rt.Done()
}
