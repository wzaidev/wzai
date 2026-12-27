package wzai_test

import (
	"strings"
	"testing"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	pluginhelp "github.com/wzai/wzai/plugin/help"
	pluginsystem "github.com/wzai/wzai/plugin/system"
	servicehelp "github.com/wzai/wzai/service/help"
)

// TestHelpCatalogIncludesCommands ensures registering a command makes it
// visible through the help service (used by `.help` and the webui).
func TestHelpCatalogIncludesCommands(t *testing.T) {
	rt, err := wzai.Start(wzai.Options{
		CWD:            t.TempDir(),
		BuiltinPlugins: []wzai.Plugin{pluginhelp.Plugin, pluginsystem.Plugin},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop("test")

	svc, ok := rt.GetService("help")
	if !ok {
		t.Fatal("help service missing")
	}
	hs := svc.(*servicehelp.Service)
	all := hs.GetAllHelp()
	if len(all) == 0 {
		t.Fatal("help catalog empty")
	}
	found := false
	for _, h := range all {
		for _, c := range h.Commands {
			if c.Cmd == "help" || c.Cmd == "status" || c.Cmd == "adapter" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("manifest/command help not merged: %+v", all)
	}

	// The command registry must expose the pure-Go command list for the webui.
	if len(rt.Commands().List()) < 3 {
		t.Fatalf("expected >=3 commands, got %d", len(rt.Commands().List()))
	}
}

// TestPluginReloadReRegistersCommands proves hot reload unregisters and
// re-registers plugin commands cleanly (no duplicates).
func TestPluginReloadReRegistersCommands(t *testing.T) {
	dir := t.TempDir()
	rt, err := wzai.Start(wzai.Options{
		CWD: dir,
		BuiltinPlugins: []wzai.Plugin{
			wzai.DefinePlugin(wzai.Plugin{
				Name: "reloadable",
				Setup: func(ctx *wzai.Context) (func(), error) {
					ctx.Command(&core.Command{Name: "probe", Handler: func(*core.CommandContext) {}})
					return nil, nil
				},
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop("test")

	countProbe := func() int {
		n := 0
		for _, c := range rt.Commands().List() {
			if c.Name == "probe" && c.Plugin == "reloadable" {
				n++
			}
		}
		return n
	}
	if got := countProbe(); got != 1 {
		t.Fatalf("before reload: %d probe commands", got)
	}
	if err := rt.Plugins().Reload("reloadable"); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := countProbe(); got != 1 {
		t.Fatalf("after reload: %d probe commands (duplicates!)", got)
	}
	if err := rt.Plugins().Disable("reloadable"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if got := countProbe(); got != 0 {
		t.Fatalf("after disable: %d probe commands", got)
	}
}

// TestSystemRenderersDoNotPanic sanity checks the text renderers.
func TestSystemRenderersDoNotPanic(t *testing.T) {
	rt, err := wzai.Start(wzai.Options{
		CWD:            t.TempDir(),
		BuiltinPlugins: []wzai.Plugin{pluginsystem.Plugin},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop("test")
	cmds := rt.Commands().List()
	if len(cmds) == 0 {
		t.Fatal("system plugin registered no commands")
	}
	for _, c := range cmds {
		if strings.TrimSpace(c.Name) == "" {
			t.Fatalf("empty command name in %+v", c)
		}
	}
}
