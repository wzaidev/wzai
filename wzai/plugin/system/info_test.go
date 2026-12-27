package pluginsystem

// system 插件“状态/信息”输出的安全性测试。
//
//  1. 运维信息里不得出现绝对路径、访问令牌或配置机密：适配器实例地址里
//     常常带着 access_token 之类的凭据，原样打进聊天消息就等于把凭据发出去
//     （命令可能在群里执行，消息还会被转发与存档）。
//  2. 这些命令对普通成员要么完全关闭、要么只给出不含特权信息的公开字段；
//     现状是“完全关闭”（命令都是 admin 级），这里把这个行为钉住。

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
)

// fixtureSecret 是假适配器实例地址里带的访问令牌。
const fixtureSecret = "SECRET-TOKEN-123"

// fixtureAdapter 是测试用的假适配器：只报告一个实例，实例地址里带令牌。
type fixtureAdapter struct{}

func (f *fixtureAdapter) Name() string { return "fixture" }

func (f *fixtureAdapter) Start(actx *core.AdapterContext) error { return nil }

func (f *fixtureAdapter) Stop(reason string) error { return nil }

// Instances 报告一个未命名实例：地址里带访问令牌与路径，用来验证输出脱敏。
func (f *fixtureAdapter) Instances() []core.AdapterInstanceInfo {
	return []core.AdapterInstanceInfo{{
		BotID:    "bot-fixture",
		Protocol: "onebotv11",
		Online:   true,
		URL:      "ws://127.0.0.1:8080/onebot?access_token=" + fixtureSecret,
	}}
}

// windowsAbsPath 匹配 Windows 绝对路径（如 C:\Users\...）。
var windowsAbsPath = regexp.MustCompile(`[A-Za-z]:\\`)

// infoHarness 是本文件专用的运行时：启动时就带上假适配器。
//
// 不用运行期改配置的方式挂适配器——那会写配置文件并触发框架的配置热重载，
// 把与本用例无关的竞争带进来（configwatch.go:71-77 的写与 runtime.go:189、
// pipeline.go:32 的读之间存在竞争，属于框架侧问题）。
type infoHarness struct {
	rt   *wzai.Runtime
	actx *core.AdapterContext

	mu      sync.Mutex
	replies []string
}

// newInfoHarness 启动一个带 system 插件与假适配器的运行时。
func newInfoHarness(t *testing.T) *infoHarness {
	t.Helper()
	dir := t.TempDir()
	cfg := fmt.Sprintf("prefix: \".\"\nowners:\n  - %q\nadmins:\n  - %q\n"+
		"plugin_configs:\n  webui:\n    enabled: false\nadapters:\n  fixture:\n    enable: true\n",
		"admin-1", "admin-1")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(cfg), 0o644))

	// 先注册假适配器，运行时才能在启动阶段把它拉起来。
	core.RegisterAdapter(core.AdapterDefinition{
		Name:    "fixture",
		Version: "9.9.9",
		Create: func(ctx core.AdapterCreateContext) (core.Adapter, error) {
			return &fixtureAdapter{}, nil
		},
	})

	rt, err := wzai.Start(wzai.Options{CWD: dir, BuiltinPlugins: []wzai.Plugin{Plugin}})
	require.NoError(t, err)
	t.Cleanup(func() {
		rt.Stop("test")
		rt.Wait()
	})

	h := &infoHarness{rt: rt}
	h.actx = core.NewAdapterContext("testbot", rt.Bus(), rt.Caps(), nil)
	return h
}

// send 投递一条消息并返回机器人回复文本（最多等 3 秒）。
func (h *infoHarness) send(t *testing.T, e *core.Event) string {
	t.Helper()
	return h.sendWithin(t, e, 3*time.Second)
}

// sendWithin 投递一条消息并在给定时间内收集回复。
func (h *infoHarness) sendWithin(t *testing.T, e *core.Event, wait time.Duration) string {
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

// assertNoSensitive 断言一段输出里不含敏感内容。
func assertNoSensitive(t *testing.T, out string, extra ...string) {
	t.Helper()
	secrets := append([]string{
		"access_token", // 查询串里的凭据键名
		fixtureSecret,  // 令牌本身
		"/onebot",      // 实例地址里的路径
		"wzai.yaml",    // 配置文件名
		"users.json",   // 账号文件
	}, extra...)
	for _, s := range secrets {
		assert.NotContains(t, out, s, "状态输出不得包含敏感内容: %s", s)
	}
	assert.NotRegexp(t, windowsAbsPath, out, "状态输出不得包含 Windows 绝对路径")
	for _, p := range []string{"/Users/", "/home/", "/tmp/", "/var/", "/etc/"} {
		assert.NotContains(t, out, p, "状态输出不得包含绝对路径片段: %s", p)
	}
}

// TestStatusCommandDoesNotLeakInternalPaths 验证状态/信息输出不含路径与机密。
func TestStatusCommandDoesNotLeakInternalPaths(t *testing.T) {
	h := newInfoHarness(t)

	// .adapter：适配器状态（实例地址里带令牌的那条路径）。
	reply := h.send(t, event("admin-1", ".adapter"))
	require.Contains(t, reply, "适配器")
	require.Contains(t, reply, "fixture", "公开字段：适配器名")
	require.Contains(t, reply, "运行中", "公开字段：运行状态")
	require.Contains(t, reply, "onebotv11", "公开字段：协议")
	require.Contains(t, reply, "bot-fixture", "公开字段：机器人 ID")
	require.Contains(t, reply, "在线", "公开字段：在线状态")
	assertNoSensitive(t, reply, h.rt.CWD())

	// .plugin list：插件清单（公开字段：名字与版本）。
	reply = h.send(t, event("admin-1", ".plugin list"))
	require.Contains(t, reply, "system")
	require.Contains(t, reply, "v1.0.0", "公开字段：插件版本")
	assertNoSensitive(t, reply, h.rt.CWD())
}

// TestStatusCommandWorksForNonAdmin 验证普通成员拿不到运维信息。
func TestStatusCommandWorksForNonAdmin(t *testing.T) {
	h := newInfoHarness(t)

	// 现状：这些命令都是 admin 级，普通成员完全没有输出（行为钉住）。
	for _, cmd := range []string{".adapter", ".plugin list", ".log 5"} {
		reply := h.sendWithin(t, event("member-1", cmd), 500*time.Millisecond)
		assert.Empty(t, reply, "普通成员执行 %q 不得得到任何输出", cmd)
	}

	// 管理员能看到完整信息；成员看到的是它的严格子集（空）。
	admin := h.send(t, event("admin-1", ".adapter"))
	require.NotEmpty(t, admin, "管理员应当拿到适配器状态")
	require.Contains(t, admin, "bot-fixture")

	member := h.sendWithin(t, event("member-1", ".adapter"), 500*time.Millisecond)
	assert.Empty(t, member)
	assert.True(t, strings.TrimSpace(member) == "" || strings.Contains(admin, member),
		"成员看到的输出必须是管理员输出的子集")
}
