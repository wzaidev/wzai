package pluginhelp

// help 目录的并发读安全与「不修改调用方数据」测试。
//
//  1. 目录会被很多 goroutine 同时读，而命令注册/注销、目录改写又一直在发生；
//     并发读必须无数据竞争，且读到的条目必须「完整」——一条命令的
//     Desc/Usage/Role/Alias 必须来自同一次注册，不能是「A 的描述 + B 的角色」
//     这种半成品条目。
//  2. 合并/读取不得改动调用方交出来的数据：调用方往往会复用同一份切片或
//     结构体，被悄悄改写就等于数据被污染（这类问题很难在事后发现）。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	servicehelp "github.com/wzai/wzai/service/help"
)

// helpTuple 描述一条命令在帮助目录里的全部可见字段。
type helpTuple struct {
	cmd   string
	desc  string
	usage string
	role  string
	alias string
}

// key 返回渲染文本可比较的键（渲染结果里没有 usage 这一项）。
func (t helpTuple) key() string {
	return strings.Join([]string{t.cmd, t.desc, t.role, t.alias}, "|")
}

// fullKey 返回包含 usage 的完整键。
func (t helpTuple) fullKey() string {
	return strings.Join([]string{t.cmd, t.desc, t.usage, t.role, t.alias}, "|")
}

// catalogHarness 是并发测试用的运行时 + 捕获到的插件上下文。
type catalogHarness struct {
	rt  *wzai.Runtime
	ctx *wzai.Context
	hs  *servicehelp.Service
}

// newCatalogHarness 启动一个带 help 插件的运行时，并捕获一个插件上下文。
func newCatalogHarness(t *testing.T) *catalogHarness {
	t.Helper()
	dir := t.TempDir()
	cfg := "prefix: \".\"\nowners:\n  - \"admin-1\"\nplugin_configs:\n  webui:\n    enabled: false\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(cfg), 0o644))

	// 借助一个测试插件把 *wzai.Context 抓出来（目录构建函数需要它）。
	var captured *wzai.Context
	capture := wzai.DefinePlugin(wzai.Plugin{
		Name: "capture",
		Setup: func(ctx *wzai.Context) (func(), error) {
			captured = ctx
			return func() {}, nil
		},
	})

	rt, err := wzai.Start(wzai.Options{CWD: dir, BuiltinPlugins: []wzai.Plugin{Plugin, capture}})
	require.NoError(t, err)
	t.Cleanup(func() {
		rt.Stop("test")
		rt.Wait()
	})
	require.NotNil(t, captured, "应当能拿到插件上下文")

	svcAny, ok := rt.GetService("help")
	require.True(t, ok, "help 服务应已注册")
	hs, ok := svcAny.(*servicehelp.Service)
	require.True(t, ok, "help 服务类型异常: %T", svcAny)
	return &catalogHarness{rt: rt, ctx: captured, hs: hs}
}

// aliasList 把别名（可能为空）转成命令用的别名列表。
func aliasList(alias string) []string {
	if alias == "" {
		return nil
	}
	return []string{alias}
}

// toServiceCommands 把 helpTuple 转成帮助服务用的命令列表。
func toServiceCommands(tps []helpTuple) []servicehelp.Command {
	out := make([]servicehelp.Command, 0, len(tps))
	for _, tp := range tps {
		out = append(out, servicehelp.Command{
			Cmd: tp.cmd, Desc: tp.desc, Usage: tp.usage,
			Role: tp.role, Plugin: "catalog", Alias: tp.alias,
		})
	}
	return out
}

// parseHelpLine 解析渲染出来的单条命令行：· .cmd (alias) — desc [role]。
func parseHelpLine(line string) (helpTuple, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "· ") {
		return helpTuple{}, false
	}
	rest := strings.TrimPrefix(line, "· ")
	if !strings.HasPrefix(rest, ".") {
		return helpTuple{}, false
	}
	rest = rest[1:]

	var tp helpTuple
	if i := strings.Index(rest, " "); i >= 0 {
		tp.cmd = rest[:i]
		rest = strings.TrimSpace(rest[i:])
	} else {
		tp.cmd = rest
		rest = ""
	}
	// 别名：(alias)
	if strings.HasPrefix(rest, "(") {
		if end := strings.Index(rest, ")"); end > 0 {
			tp.alias = rest[1:end]
			rest = strings.TrimSpace(rest[end+1:])
		}
	}
	// 描述：— desc，角色标记 [role] 跟在描述后面。
	// 注意破折号是多字节字符，只能按前缀整段裁掉，不能按字节切片。
	if strings.HasPrefix(rest, "— ") {
		rest = strings.TrimPrefix(rest, "— ")
		if i := strings.LastIndex(rest, " ["); i >= 0 && strings.HasSuffix(rest, "]") {
			tp.role = rest[i+2 : len(rest)-1]
			rest = rest[:i]
		}
		tp.desc = rest
	}
	return tp, tp.cmd != ""
}

// mustJSON 把任意值序列化成稳定的 JSON 文本，用于逐字节比较。
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}

// TestHelpCatalogIsSafeUnderConcurrentReads 验证并发读目录既无竞争也不会读到半成品。
func TestHelpCatalogIsSafeUnderConcurrentReads(t *testing.T) {
	h := newCatalogHarness(t)

	// 每个命令的字段组合各不相同，这样「A 的描述 + B 的角色」这种半成品
	// 在比对时就会露出来。
	base := []helpTuple{
		{cmd: "cat-alpha", desc: "desc-alpha", usage: "usage-alpha", role: "admin", alias: "别名A"},
		{cmd: "cat-beta", desc: "desc-beta", usage: "usage-beta", role: "", alias: ""},
		{cmd: "cat-gamma", desc: "desc-gamma", usage: "usage-gamma", role: "owner", alias: "别名C"},
	}
	// 改写版：目录被更新时整体换成另一套自洽的字段。
	churn := []helpTuple{
		{cmd: "cat-alpha", desc: "desc-alpha-v2", usage: "usage-alpha-v2", role: "member", alias: "别名A2"},
		{cmd: "cat-beta", desc: "desc-beta-v2", usage: "usage-beta-v2", role: "admin", alias: "别名B2"},
		{cmd: "cat-gamma", desc: "desc-gamma-v2", usage: "usage-gamma-v2", role: "", alias: ""},
	}
	// 临时命令：注册后马上注销，读者看到或看不到都算合法。
	churnCmd := helpTuple{cmd: "cat-churn", desc: "desc-churn", usage: "usage-churn", role: "admin", alias: "别名D"}

	allowedKey := map[string]bool{}
	allowedFull := map[string]bool{}
	for _, tp := range append(append(append([]helpTuple{}, base...), churn...), churnCmd) {
		allowedKey[tp.key()] = true
		allowedFull[tp.fullKey()] = true
	}

	for _, tp := range base {
		h.rt.Commands().Register("catalog", &core.Command{
			Name:        tp.cmd,
			Description: tp.desc,
			Usage:       tp.usage,
			Permission:  core.Role(tp.role),
			Aliases:     aliasList(tp.alias),
		})
	}

	// 写者：不停改写帮助目录（运行期 syncHelpCatalog 干的正是这件事），
	// 同时在命令注册表里注册/注销命令。
	var merges atomic.Int64
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			h.hs.MergeCommands(toServiceCommands(base))
			h.hs.MergeCommands(toServiceCommands(churn))
			merges.Add(2)
			unreg := h.rt.Commands().Register("catalog", &core.Command{
				Name:        churnCmd.cmd,
				Description: churnCmd.desc,
				Usage:       churnCmd.usage,
				Permission:  core.Role(churnCmd.role),
				Aliases:     aliasList(churnCmd.alias),
			})
			unreg()
		}
	}()

	// 读者：多个 goroutine 同时构建目录快照并渲染帮助页。
	var mu sync.Mutex
	var problems []string
	record := func(format string, args ...any) {
		mu.Lock()
		problems = append(problems, fmt.Sprintf(format, args...))
		mu.Unlock()
	}

	var readers sync.WaitGroup
	for g := 0; g < 8; g++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for i := 0; i < 100; i++ {
				catalog := helpCatalog(h.ctx)
				entry, ok := catalog["catalog"]
				if !ok {
					record("目录快照里缺少 catalog 插件")
					continue
				}
				for _, c := range entry.Commands {
					tp := helpTuple{cmd: c.Cmd, desc: c.Desc, usage: c.Usage, role: c.Role, alias: c.Alias}
					if !allowedFull[tp.fullKey()] {
						record("目录条目的字段来自不同注册: %+v", tp)
					}
				}
				for _, line := range strings.Split(renderHelp(h.ctx, "catalog"), "\n") {
					tp, ok := parseHelpLine(line)
					if !ok {
						continue
					}
					if !allowedKey[tp.key()] {
						record("渲染行的字段来自不同注册: %+v", tp)
					}
				}
			}
		}()
	}
	readers.Wait()
	close(stop)
	writer.Wait()

	assert.Positive(t, merges.Load(), "写者应当真的改写过目录")
	if len(problems) > 0 {
		t.Logf("问题样本（前 5 条）: %v", problems[:min(len(problems), 5)])
	}
	assert.Empty(t, problems, "并发读不允许出现半成品条目")
}

// TestHelpMergeDoesNotMutateCallerSlices 验证合并与读取都不改调用方的数据。
func TestHelpMergeDoesNotMutateCallerSlices(t *testing.T) {
	h := newCatalogHarness(t)

	// 调用方交给合并函数的切片：合并前后必须逐字节一致。
	callerCmds := []servicehelp.Command{
		{Cmd: "merge-alpha", Desc: "merge-desc-alpha", Usage: "merge-usage-alpha", Plugin: "mergeplug", Alias: "别名M"},
		{Cmd: "merge-beta", Desc: "merge-desc-beta", Usage: "merge-usage-beta", Plugin: "mergeplug", Alias: ""},
	}
	callerBefore := mustJSON(t, callerCmds)

	h.hs.MergeCommands(callerCmds)
	h.hs.MergeCommands(callerCmds)
	assert.Equal(t, callerBefore, mustJSON(t, callerCmds), "合并不得改动调用方传入的切片")

	// 调用方复用同一份切片再合并一次，结果仍应一致（说明上一次没有污染它）。
	h.hs.MergeCommands(callerCmds)
	assert.Equal(t, callerBefore, mustJSON(t, callerCmds), "复用调用方切片时数据必须保持原样")

	// 读取路径涉及的三份共享数据：帮助目录、插件 manifest、命令注册表。
	catalogBefore := mustJSON(t, h.hs.GetAllHelp())
	manifestBefore := mustJSON(t, Plugin.Manifest.Help.Commands)
	registryBefore := mustJSON(t, h.rt.Commands().List())

	for i := 0; i < 5; i++ {
		_ = helpCatalog(h.ctx)
		_ = renderHelp(h.ctx, "")
		_ = renderHelp(h.ctx, "help")
	}

	assert.Equal(t, catalogBefore, mustJSON(t, h.hs.GetAllHelp()), "读取路径不得改动帮助目录")
	assert.Equal(t, manifestBefore, mustJSON(t, Plugin.Manifest.Help.Commands), "读取路径不得改动插件 manifest")
	assert.Equal(t, registryBefore, mustJSON(t, h.rt.Commands().List()), "读取路径不得改动命令注册表")
	assert.Equal(t, callerBefore, mustJSON(t, callerCmds), "读取路径不得改动调用方切片")
}
