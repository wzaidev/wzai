package servicehelp

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmptyRegistry(t *testing.T) {
	svc := New()
	assert.Empty(t, svc.SortedPlugins())
	assert.Empty(t, svc.GetAllHelp())

	h, ok := svc.GetHelp("missing")
	assert.False(t, ok)
	assert.Nil(t, h)
}

func TestRegisterAndGetHelp(t *testing.T) {
	svc := New()
	svc.RegisterHelp("demo", PluginHelp{
		Title:       "演示",
		Description: "描述",
		Commands:    []Command{{Cmd: "a", Desc: "A"}},
	})

	h, ok := svc.GetHelp("demo")
	require.True(t, ok)
	assert.Equal(t, "演示", h.Title)
	require.Len(t, h.Commands, 1)
	assert.Equal(t, "a", h.Commands[0].Cmd)

	all := svc.GetAllHelp()
	require.Len(t, all, 1)
	assert.Equal(t, "演示", all["demo"].Title)

	svc.UnregisterHelp("demo")
	_, ok = svc.GetHelp("demo")
	assert.False(t, ok)
}

func TestMergeCommandsCreatesPluginEntries(t *testing.T) {
	svc := New()
	svc.MergeCommands([]Command{
		{Cmd: "b", Desc: "B", Plugin: "demo"},
		{Cmd: "a", Desc: "A", Plugin: "demo"},
	})

	h, ok := svc.GetHelp("demo")
	require.True(t, ok)
	require.Len(t, h.Commands, 2)
	// 命令按名称排序。
	assert.Equal(t, "a", h.Commands[0].Cmd)
	assert.Equal(t, "b", h.Commands[1].Cmd)
	assert.Equal(t, []string{"demo"}, svc.SortedPlugins())
}

func TestMergeCommandsUpdatesExistingEntries(t *testing.T) {
	svc := New()
	svc.RegisterHelp("demo", PluginHelp{
		Title: "标题",
		Commands: []Command{
			{Cmd: "a", Desc: "旧描述"},
		},
	})
	svc.MergeCommands([]Command{
		{Cmd: "a", Desc: "新描述", Usage: "a [x]", Role: "admin", Plugin: "demo", Alias: "aa"},
	})

	h, ok := svc.GetHelp("demo")
	require.True(t, ok)
	require.Len(t, h.Commands, 1)
	assert.Equal(t, "新描述", h.Commands[0].Desc)
	assert.Equal(t, "a [x]", h.Commands[0].Usage)
	assert.Equal(t, "admin", h.Commands[0].Role)
	assert.Equal(t, "aa", h.Commands[0].Alias)
	// 清单里的标题优先保留。
	assert.Equal(t, "标题", h.Title)
}

func TestMergeCommandsKeepsManifestDescription(t *testing.T) {
	svc := New()
	svc.RegisterHelp("demo", PluginHelp{Title: "标题", Description: "描述"})
	svc.MergeCommands([]Command{{Cmd: "a", Plugin: "demo"}})

	h, ok := svc.GetHelp("demo")
	require.True(t, ok)
	assert.Equal(t, "描述", h.Description)
}

func TestGetHelpReturnsDeepCopy(t *testing.T) {
	svc := New()
	svc.RegisterHelp("demo", PluginHelp{
		Title:    "标题",
		Commands: []Command{{Cmd: "a", Desc: "原始"}},
	})

	got, ok := svc.GetHelp("demo")
	require.True(t, ok)
	got.Title = "篡改"
	got.Commands[0].Desc = "篡改"
	got.Commands = append(got.Commands, Command{Cmd: "b"})

	again, ok := svc.GetHelp("demo")
	require.True(t, ok)
	assert.Equal(t, "标题", again.Title)
	require.Len(t, again.Commands, 1)
	assert.Equal(t, "原始", again.Commands[0].Desc)
}

func TestGetAllHelpReturnsDeepCopy(t *testing.T) {
	svc := New()
	svc.RegisterHelp("demo", PluginHelp{
		Title:    "标题",
		Commands: []Command{{Cmd: "a", Desc: "原始"}},
	})

	all := svc.GetAllHelp()
	all["demo"].Title = "篡改"
	all["demo"].Commands[0].Desc = "篡改"
	delete(all, "demo")

	again := svc.GetAllHelp()
	require.Contains(t, again, "demo")
	assert.Equal(t, "标题", again["demo"].Title)
	assert.Equal(t, "原始", again["demo"].Commands[0].Desc)
}

func TestRegisterHelpCopiesInput(t *testing.T) {
	svc := New()
	cmds := []Command{{Cmd: "a", Desc: "原始"}}
	svc.RegisterHelp("demo", PluginHelp{Title: "标题", Commands: cmds})

	// 调用方之后修改自己的切片，不能影响服务内部状态。
	cmds[0].Desc = "篡改"

	h, ok := svc.GetHelp("demo")
	require.True(t, ok)
	assert.Equal(t, "原始", h.Commands[0].Desc)
}

func TestConcurrentMergeAndRead(t *testing.T) {
	svc := New()
	svc.RegisterHelp("demo", PluginHelp{Title: "标题", Commands: []Command{{Cmd: "seed"}}})

	var stop = make(chan struct{})

	// 写方：不断合并命令。
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 0; i < 200; i++ {
			svc.MergeCommands([]Command{{Cmd: "cmd", Desc: "d", Plugin: "demo", Role: "member"}})
		}
		close(stop)
	}()

	// 读方：并发读取目录与条目，-race 下不得报数据竞争。
	var readerWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, name := range svc.SortedPlugins() {
					if h, ok := svc.GetHelp(name); ok {
						for _, c := range h.Commands {
							_ = c.Cmd
						}
					}
				}
				for _, h := range svc.GetAllHelp() {
					_ = h.Commands
				}
			}
		}()
	}

	writerWG.Wait()
	readerWG.Wait()
}
