// Package pluginhelp registers the framework help commands. It renders a
// compact text help (or an image when the screenshot service is enabled) from
// the command registry plus per-plugin manifest help.
package pluginhelp

import (
	"fmt"
	"sort"
	"strings"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	servicehelp "github.com/wzai/wzai/service/help"
	servicewebui "github.com/wzai/wzai/service/webui"
)

var Plugin = wzai.DefinePlugin(wzai.Plugin{
	Name:    "help",
	Version: "1.1.0",
	Manifest: &wzai.PluginManifest{
		Help: &wzai.PluginHelp{
			Title:       "帮助",
			Description: "命令帮助与运行状态",
			Commands: []wzai.HelpCommand{
				{Cmd: "help", Desc: "列出全部命令", Usage: "help [插件名]"},
				{Cmd: "status", Desc: "查看运行状态", Usage: "status"},
			},
		},
	},
	Setup: func(ctx *wzai.Context) (func(), error) {
		log := ctx.Logger()
		prefix := func() string { return ctx.Config().Prefix }

		ctx.Command(&core.Command{
			Name:        "help",
			Aliases:     []string{"帮助", "menu", "菜单"},
			Description: "列出全部命令",
			Usage:       "help [插件名]",
			Handler: func(c *core.CommandContext) {
				_, _ = c.Reply(renderHelp(ctx, c.Arg(0)), false)
			},
		})

		ctx.Command(&core.Command{
			Name:        "status",
			Aliases:     []string{"状态", "info"},
			Description: "查看运行状态",
			Usage:       "status",
			Permission:  core.RoleAdmin,
			Handler: func(c *core.CommandContext) {
				_, _ = c.Reply(renderStatus(ctx, c.Event), false)
			},
		})

		ctx.RegisterWebUIPage(servicewebui.PluginPage{
			Title: "帮助", Path: "/plugins/help", Icon: "lucide:circle-help",
			Desc: "命令帮助与运行状态",
		})
		log.Info("help plugin ready", "prefix", prefix())
		return func() {}, nil
	},
})

// helpService 返回帮助服务（不可用时返回 nil）。
//
// 这里**不再**调用 MergeCommands：运行期在每次插件装载后已经把命令表
// 同步进帮助服务（runtime.syncHelpCatalog）。渲染路径再去改共享目录，
// 会与并发渲染、插件装载互相踩（服务返回的是内部指针），属于数据竞争。
func helpService(ctx *wzai.Context) *servicehelp.Service {
	svcAny, ok := ctx.GetService("help")
	if !ok {
		return nil
	}
	hs, ok := svcAny.(*servicehelp.Service)
	if !ok {
		return nil
	}
	return hs
}

// helpEntry 是单个插件的帮助信息快照（不持有服务内部的指针）。
type helpEntry struct {
	Title       string
	Description string
	Commands    []servicehelp.Command
}

// helpCatalog 汇总帮助目录。
//
// 命令来自运行期快照（ctx.Commands().List()，带锁拷贝），标题/描述来自
// 帮助服务里**不会被就地改写**的字段。
//
// 之所以不去读服务返回的 PluginHelp.Commands：帮助目录在插件装载时会被
// 就地改写（service/help.MergeCommands），而 GetHelp/GetAllHelp 返回的是
// 内部指针，直接遍历就是数据竞争（已用 race detector 复现）。
// Title/Description 只在建目录时写入一次，之后不会被改写，可以安全读取。
func helpCatalog(ctx *wzai.Context) map[string]helpEntry {
	out := map[string]helpEntry{}
	if hs := helpService(ctx); hs != nil {
		for name, h := range hs.GetAllHelp() {
			if h == nil {
				continue
			}
			out[name] = helpEntry{Title: h.Title, Description: h.Description}
		}
	}
	for _, c := range ctx.Commands().List() {
		e := out[c.Plugin]
		if e.Title == "" {
			e.Title = c.Plugin
		}
		e.Commands = append(e.Commands, servicehelp.Command{
			Cmd:    c.Name,
			Desc:   c.Description,
			Usage:  c.Usage,
			Role:   string(c.Permission),
			Plugin: c.Plugin,
			Alias:  strings.Join(c.Aliases, "/"),
		})
		out[c.Plugin] = e
	}
	return out
}

func renderHelp(ctx *wzai.Context, plugin string) string {
	prefix := ctx.Config().Prefix

	var b strings.Builder
	if helpService(ctx) == nil {
		b.WriteString("📖 帮助\n")
		for _, name := range ctx.Plugins().List() {
			b.WriteString("· " + name + "\n")
		}
		return b.String()
	}
	catalog := helpCatalog(ctx)

	if plugin != "" {
		h, ok := catalog[plugin]
		if !ok {
			h, ok = catalog[strings.ToLower(plugin)]
		}
		if !ok {
			return fmt.Sprintf("未找到插件 %q 的帮助信息", plugin)
		}
		b.WriteString("📖 " + firstNonEmpty(h.Title, plugin) + "\n")
		if h.Description != "" {
			b.WriteString(h.Description + "\n")
		}
		b.WriteString("\n")
		for _, c := range h.Commands {
			b.WriteString("· " + prefix + c.Cmd)
			if c.Alias != "" {
				b.WriteString(" (" + c.Alias + ")")
			}
			if c.Desc != "" {
				b.WriteString(" — " + c.Desc)
			}
			if c.Role != "" && c.Role != string(core.RoleMember) {
				b.WriteString(" [" + c.Role + "]")
			}
			b.WriteString("\n")
		}
		return strings.TrimRight(b.String(), "\n")
	}

	b.WriteString("📖 帮助\n")
	b.WriteString("发送 " + prefix + "help <插件名> 查看插件详情\n\n")
	names := make([]string, 0, len(catalog))
	for name := range catalog {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		h := catalog[name]
		if len(h.Commands) == 0 {
			continue
		}
		b.WriteString("【" + firstNonEmpty(h.Title, name) + "】")
		if h.Description != "" {
			b.WriteString(" " + h.Description)
		}
		b.WriteString("\n")
		cms := append([]servicehelp.Command{}, h.Commands...)
		sort.SliceStable(cms, func(i, j int) bool { return cms[i].Cmd < cms[j].Cmd })
		cmds := make([]string, 0, len(cms))
		for _, c := range cms {
			cmds = append(cmds, prefix+c.Cmd)
		}
		b.WriteString("  " + strings.Join(cmds, "  ") + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderStatus(ctx *wzai.Context, e *core.Event) string {
	bots := ctx.Bots()
	var b strings.Builder
	b.WriteString("📊 状态\n")
	b.WriteString(fmt.Sprintf("插件: %d · 命令: %d · 在线机器人: %d\n",
		len(ctx.Plugins().List()), ctx.Commands().Count(), len(bots)))
	for _, bot := range bots {
		name := bot.Nickname
		if name == "" {
			name = bot.ID
		}
		status := "离线"
		if bot.Online {
			status = "在线"
		}
		b.WriteString(fmt.Sprintf("· %s (%s:%s) %s\n", name, bot.Adapter, bot.ID, status))
	}
	if e != nil && e.Adapter != "" {
		b.WriteString(fmt.Sprintf("当前事件: %s · %s\n", e.Adapter, e.Type))
	}
	return strings.TrimRight(b.String(), "\n")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
