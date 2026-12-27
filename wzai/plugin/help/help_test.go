package pluginhelp

// help 插件的回归测试。
//
// 关注三件事：
//  1. 普通路径：.help / .help <插件名> 能正确渲染命令目录；
//  2. 权限路径：.status 是管理员命令，普通成员拿不到任何输出；
//  3. 渲染路径不得修改共享的帮助目录（并发渲染时不能出现数据竞争）。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	servicehelp "github.com/wzai/wzai/service/help"
)

const (
	adminUser  = "admin-1"
	memberUser = "member-1"
)

// harness 是命令测试用的运行时 + 回复捕获器。
type harness struct {
	rt   *wzai.Runtime
	actx *core.AdapterContext

	mu      sync.Mutex
	replies []string
}

// newHarness 启动一个带 help + system 插件的运行时。
func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	cfg := fmt.Sprintf(`prefix: "."
owners:
  - %q
admins:
  - %q
plugin_configs:
  webui:
    enabled: false
`, adminUser, adminUser)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(cfg), 0o644))

	rt, err := wzai.Start(wzai.Options{CWD: dir, BuiltinPlugins: []wzai.Plugin{Plugin}})
	require.NoError(t, err)
	t.Cleanup(func() {
		rt.Stop("test")
		rt.Wait()
	})

	h := &harness{rt: rt}
	h.actx = core.NewAdapterContext("testbot", rt.Bus(), rt.Caps(), nil)
	return h
}

// event 造一条私聊消息事件。
func event(userID, text string) *core.Event {
	return &core.Event{
		Kind:        core.KindMessage,
		Type:        "message.private",
		Adapter:     "testbot",
		BotID:       "bot-1",
		MessageType: "private",
		UserID:      userID,
		MessageID:   fmt.Sprintf("m-%d", time.Now().UnixNano()),
		Message:     core.AsMessage(text),
		RawMessage:  text,
		Sender:      core.SenderInfo{UserID: userID, Nickname: userID},
	}
}

// send 投递一条消息并返回机器人回复文本（最多等 3 秒）。
func (h *harness) send(t *testing.T, e *core.Event) string {
	t.Helper()
	return h.sendWithin(t, e, 3*time.Second)
}

// sendWithin 投递一条消息并在给定时间内收集回复。
func (h *harness) sendWithin(t *testing.T, e *core.Event, wait time.Duration) string {
	t.Helper()
	h.mu.Lock()
	h.replies = nil
	h.mu.Unlock()

	e.Bot = &core.Bot{
		ID:      "bot-1",
		Adapter: "testbot",
		SendMessage: func(target core.MessageTarget, msg *core.Message) (*core.SentMessage, error) {
			h.mu.Lock()
			h.replies = append(h.replies, msg.Text())
			h.mu.Unlock()
			return &core.SentMessage{MessageID: "sent-1"}, nil
		},
	}
	h.actx.DispatchRaw(e)

	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		n := len(h.replies)
		h.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.replies, "\n")
}

// TestHelpListsCommands 验证 .help 能列出命令目录。
func TestHelpListsCommands(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(memberUser, ".help"))
	require.Contains(t, reply, "帮助")
	assert.Contains(t, reply, ".help", "帮助里应当包含自己的命令")
	assert.Contains(t, reply, ".status", "帮助里应当包含 status 命令")
}

// TestHelpForPlugin 验证 .help <插件名> 能渲染插件详情。
func TestHelpForPlugin(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(memberUser, ".help help"))
	require.Contains(t, reply, "帮助")
	assert.Contains(t, reply, ".help")

	// 未知插件给出明确提示，且不泄漏目录内容
	reply = h.send(t, event(memberUser, ".help definitely-missing"))
	assert.Contains(t, reply, "未找到插件")
}

// TestStatusRequiresAdmin 验证 .status 是管理员命令。
func TestStatusRequiresAdmin(t *testing.T) {
	h := newHarness(t)

	// 普通成员：命令被拦截，不应有任何输出
	reply := h.sendWithin(t, event(memberUser, ".status"), 500*time.Millisecond)
	assert.Empty(t, reply, "普通成员不得拿到状态输出")

	// 管理员：正常返回
	reply = h.send(t, event(adminUser, ".status"))
	require.Contains(t, reply, "状态")
	assert.Contains(t, reply, "插件:")
}

// TestHelpRenderDoesNotMutateCatalog 验证渲染路径不会改动共享帮助目录。
//
// 渲染时调用 MergeCommands 会与并发渲染互相踩（服务返回内部指针），
// 这里锁定「渲染前后目录不变」这一行为。
func TestHelpRenderDoesNotMutateCatalog(t *testing.T) {
	h := newHarness(t)

	svcAny, ok := h.rt.GetService("help")
	require.True(t, ok)
	hs, ok := svcAny.(*servicehelp.Service)
	require.True(t, ok)

	before := hs.GetAllHelp()
	beforeCount := 0
	for _, ph := range before {
		beforeCount += len(ph.Commands)
	}
	require.Positive(t, beforeCount, "帮助目录应当已经由运行期同步")

	for i := 0; i < 3; i++ {
		reply := h.send(t, event(memberUser, ".help"))
		require.Contains(t, reply, "帮助")
	}

	after := hs.GetAllHelp()
	afterCount := 0
	for _, ph := range after {
		afterCount += len(ph.Commands)
	}
	assert.Equal(t, beforeCount, afterCount, "渲染不得改变帮助目录的条目数")
}

// TestConcurrentHelpRendersAreRaceFree 验证并发渲染不会产生数据竞争。
//
// 旧实现在渲染时调用 MergeCommands（写共享目录）并直接读取服务返回的
// 内部指针，多条 .help 并发时会被 race detector 抓到。
func TestConcurrentHelpRendersAreRaceFree(t *testing.T) {
	h := newHarness(t)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				e := event(memberUser, ".help")
				e.Bot = &core.Bot{
					ID:      "bot-1",
					Adapter: "testbot",
					SendMessage: func(target core.MessageTarget, msg *core.Message) (*core.SentMessage, error) {
						return &core.SentMessage{MessageID: "sent-1"}, nil
					},
				}
				h.actx.DispatchRaw(e)
			}
		}()
	}
	wg.Wait()
}
