// Package pluginsystem is a compact port of mioku's builtin core ops: adapter
// inspection, plugin lifecycle (list/enable/disable/reload), runtime log tail
// and help-safe restart. Commands are admin-gated.
package pluginsystem

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
)

// Plugin is the system plugin entry.
var Plugin = wzai.DefinePlugin(wzai.Plugin{
	Name:        "system",
	Version:     "1.0.0",
	Description: "运行状态、适配器与插件管理、日志查看",
	Priority:    10, // load early so its commands register first
	Manifest: &wzai.PluginManifest{
		Help: &wzai.PluginHelp{
			Title:       "系统",
			Description: "框架运维命令",
			Commands: []wzai.HelpCommand{
				{Cmd: "adapter", Desc: "查看适配器状态", Usage: "adapter", Role: "admin"},
				{Cmd: "plugin", Desc: "插件列表/重载/禁用", Usage: "plugin [list|reload|disable] [名称]", Role: "admin"},
				{Cmd: "log", Desc: "查看最近日志", Usage: "log [行数]", Role: "admin"},
			},
		},
	},
	Setup: func(ctx *wzai.Context) (func(), error) {
		ctx.Command(&core.Command{
			Name:        "adapter",
			Aliases:     []string{"适配器", "adapters"},
			Description: "查看适配器状态",
			Usage:       "adapter",
			Permission:  core.RoleAdmin,
			Handler: func(c *core.CommandContext) {
				_, _ = c.Reply(renderAdapters(ctx), false)
			},
		})

		ctx.Command(&core.Command{
			Name:        "plugin",
			Aliases:     []string{"插件"},
			Description: "插件列表/重载/禁用",
			Usage:       "plugin [list|reload|disable] [名称]",
			Permission:  core.RoleAdmin,
			Handler: func(c *core.CommandContext) {
				sub := strings.ToLower(c.Arg(0))
				name := c.Arg(1)
				switch sub {
				case "", "list", "列表":
					_, _ = c.Reply(renderPlugins(ctx), false)
				case "reload", "重载":
					if name == "" {
						_, _ = c.Reply("用法: plugin reload <名称>", false)
						return
					}
					if err := wzai.ProtectedCorePluginError(name); err != nil {
						_, _ = c.Reply(err.Error(), false)
						return
					}
					if err := ctx.Plugins().Reload(name); err != nil {
						_, _ = c.Reply("重载失败: "+err.Error(), false)
						return
					}
					_, _ = c.Reply("已重载插件 "+name, false)
				case "disable", "禁用":
					if name == "" {
						_, _ = c.Reply("用法: plugin disable <名称>", false)
						return
					}
					if name == "system" {
						_, _ = c.Reply("不能禁用系统插件", false)
						return
					}
					if err := wzai.ProtectedCorePluginError(name); err != nil {
						_, _ = c.Reply(err.Error(), false)
						return
					}
					if err := ctx.Plugins().Disable(name); err != nil {
						_, _ = c.Reply("禁用失败: "+err.Error(), false)
						return
					}
					_, _ = c.Reply("已禁用插件 "+name, false)
				default:
					_, _ = c.Reply("用法: plugin [list|reload|disable] [名称]", false)
				}
			},
		})

		ctx.Command(&core.Command{
			Name:        "log",
			Aliases:     []string{"日志"},
			Description: "查看最近日志",
			Usage:       "log [行数]",
			Permission:  core.RoleAdmin,
			Handler: func(c *core.CommandContext) {
				n := 30
				if v := c.Arg(0); v != "" {
					parsed, err := parsePositive(v)
					if err != nil {
						// 行数非法时明确告知，不要默默换成默认行数。
						_, _ = c.Reply("日志行数无效，请输入正整数。", false)
						return
					}
					n = parsed
				}
				if n > 200 {
					n = 200
				}
				lines := ctx.RecentLogs(n)
				if len(lines) == 0 {
					_, _ = c.Reply("暂无日志", false)
					return
				}
				_, _ = c.Reply(strings.Join(lines, "\n"), false)
			},
		})

		return func() {}, nil
	},
})

func renderAdapters(ctx *wzai.Context) string {
	var b strings.Builder
	b.WriteString("🔌 适配器\n")
	defs := ctx.AdapterNames()
	if len(defs) == 0 {
		b.WriteString("（无已注册适配器）")
		return b.String()
	}
	sort.Strings(defs)
	for _, name := range defs {
		state := "已停止"
		if ctx.AdapterRunning(name) {
			state = "运行中"
		}
		b.WriteString(fmt.Sprintf("· %s — %s\n", name, state))
		for _, inst := range ctx.AdapterInstances(name) {
			online := "离线"
			if inst.Online {
				online = "在线"
			}
			label := inst.Name
			if label == "" {
				label = redactEndpoint(inst.URL)
			}
			if label == "" {
				label = "(未命名实例)"
			}
			if inst.Protocol != "" {
				label += " (" + inst.Protocol + ")"
			}
			if inst.BotID != "" {
				label += " → " + inst.BotID
			}
			b.WriteString(fmt.Sprintf("   · %s %s\n", label, online))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderPlugins(ctx *wzai.Context) string {
	var b strings.Builder
	b.WriteString("🧩 插件\n")
	names := ctx.Plugins().List()
	sort.Strings(names)
	for _, name := range names {
		info, ok := ctx.PluginInfo(name)
		line := "· " + name
		if ok && info.Version != "" {
			line += " v" + info.Version
		}
		if ok && info.Description != "" {
			line += " — " + info.Description
		}
		b.WriteString(line + "\n")
	}
	b.WriteString(fmt.Sprintf("\n命令数: %d", ctx.Commands().Count()))
	return b.String()
}

// redactEndpoint 把适配器实例地址收敛成 scheme://host。
//
// 实例地址里经常带着访问令牌（例如 ws://host/onebot?access_token=xxx），
// 原样打进聊天消息等于把凭据发出去——运维命令可能在群里执行，消息还会被
// 转发与存档。路径、查询串、userinfo 一律去掉；解析不出主机名的（例如本地
// 套接字路径）直接不显示，避免顺带泄露绝对路径。
func redactEndpoint(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// parsePositive 解析正整数（用于 .log 的行数）。
//
// 之前用 fmt.Sscanf 解析：它会把 "12abc"、"1 2" 这类脏输入截断成 12 / 1，
// 用户以为要 12 行，实际拿到的是被截断后的行数，且没有任何提示。
// 这里改成严格解析，脏输入直接报错，由调用方给出明确反馈。
func parsePositive(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		return 0, fmt.Errorf("must be positive")
	}
	return n, nil
}
