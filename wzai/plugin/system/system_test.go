package pluginsystem

// system 插件的回归测试。
//
// 关注三件事：
//  1. 普通路径：.plugin list / .adapter / .log 能正常返回；
//  2. 权限路径：这些命令都是管理员命令，普通成员拿不到任何输出；
//  3. 输入处理：.log 的行数必须是正整数，脏输入要明确报错而不是被截断。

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

// newHarness 启动一个带 system 插件的运行时。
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

// TestSystemCommandsRequireAdmin 验证运维命令只对管理员开放。
func TestSystemCommandsRequireAdmin(t *testing.T) {
	h := newHarness(t)

	for _, cmd := range []string{".adapter", ".plugin list", ".log 10"} {
		reply := h.sendWithin(t, event(memberUser, cmd), 500*time.Millisecond)
		assert.Empty(t, reply, "普通成员执行 %q 不得得到任何输出", cmd)
	}
}

// TestSystemPluginList 验证管理员能看到插件列表。
func TestSystemPluginList(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, ".plugin list"))
	require.Contains(t, reply, "插件")
	assert.Contains(t, reply, "system", "插件列表里应当包含 system 自身")
	assert.Contains(t, reply, "命令数:")
}

// TestSystemAdapterList 验证管理员能看到适配器列表。
func TestSystemAdapterList(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, ".adapter"))
	require.Contains(t, reply, "适配器")
}

// TestSystemLogCommand 验证日志命令在管理员下可用。
func TestSystemLogCommand(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, ".log 5"))
	assert.NotEmpty(t, reply, "管理员执行 .log 应当有回复（内容或“暂无日志”）")
}

// TestSystemLogRejectsInvalidLineCount 验证脏行数被明确拒绝。
func TestSystemLogRejectsInvalidLineCount(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, ".log 12abc"))
	assert.Contains(t, reply, "日志行数无效", "脏输入必须明确报错，不能被截断成 12")
}

// TestParsePositive 覆盖行数解析的正常与异常路径。
func TestParsePositive(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    int
		wantErr bool
	}{
		{name: "普通数字", in: "10", want: 10},
		{name: "带空格", in: "  20  ", want: 20},
		{name: "零", in: "0", wantErr: true},
		{name: "负数", in: "-1", wantErr: true},
		{name: "非数字", in: "abc", wantErr: true},
		{name: "空串", in: "", wantErr: true},
		{name: "尾随垃圾", in: "12abc", wantErr: true},
		{name: "多个数字", in: "1 2", wantErr: true},
		{name: "浮点数", in: "1.5", wantErr: true},
		{name: "溢出", in: "99999999999999999999", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePositive(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestSystemCannotDisableItself 验证系统插件自身受保护。
func TestSystemCannotDisableItself(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, ".plugin disable system"))
	assert.Contains(t, reply, "系统插件")
	assert.True(t, h.rt.Plugins().IsLoaded("system"), "system 插件必须仍在运行")
}

// TestSystemCannotDisableOrReloadHuman 验证 human 常驻核心插件在命令层受到保护。
func TestSystemCannotDisableOrReloadHuman(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, ".plugin disable human"))
	assert.Contains(t, reply, "常驻核心插件", "禁用 human 必须返回清晰的核心插件保护错误")
	assert.Contains(t, reply, "重启进程")

	reply = h.send(t, event(adminUser, ".plugin reload human"))
	assert.Contains(t, reply, "常驻核心插件", "重载 human 必须返回清晰的核心插件保护错误")
	assert.Contains(t, reply, "重启进程")
}

// TestSystemReloadUnknownPlugin 验证重载不存在的插件会给出错误提示。
func TestSystemReloadUnknownPlugin(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, ".plugin reload definitely-missing"))
	assert.Contains(t, reply, "重载失败")
}

// TestSystemPluginUsage 验证缺少参数时给出用法提示。
func TestSystemPluginUsage(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, ".plugin reload"))
	assert.Contains(t, reply, "用法")

	reply = h.send(t, event(adminUser, ".plugin disable"))
	assert.Contains(t, reply, "用法")
}
