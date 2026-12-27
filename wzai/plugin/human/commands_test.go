package human

// human 插件命令的权限/可见性回归测试（commands.go）。
//
// 这些命令都碰「不该被别人看到的东西」：
//   - notes / memory / review / consolidate 要求管理员权限；
//   - notes 在**群聊**里还要额外过滤掉「当前场合不能说」的笔记
//     （别人的私聊原文绝不能打到群里）。
//
// 测试通过真实运行时驱动：wzai.Start 起一个带 human 插件的实例，
// 用一个假的适配器上下文投递事件，并捕获 bot 的回复文本。

import (
	"context"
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
	humanagent "github.com/wzai/wzai/pkg/agent"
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

// newHarness 启动一个带 human 插件的运行时。
//
// 关键点：
//   - disable_webui: true —— 否则 agent 内核会去绑固定的 0.0.0.0:8010，
//     与其它实例冲突时插件启动失败，测试会一直卡到测试超时；
//   - instance_dir 指向临时目录的绝对路径 —— 不能让测试把数据写进源码树。
func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	// agent 实例目录**不**用 t.TempDir()：里面会留下 SQLite 的
	// memorix.db / -wal / -shm，只要还有一个句柄没关，
	// t.TempDir() 的自动清理就会失败并把测试判为 FAIL。
	// 这里自己建目录、关停后再尽力删除，删除失败也不影响测试结论。
	instanceDir, err := os.MkdirTemp("", "human-agent-instance-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(instanceDir) })

	cfg := fmt.Sprintf(`prefix: "."
owners:
  - %q
admins:
  - %q
plugin_configs:
  human:
    enabled: true
    disable_webui: true
    instance_dir: %q
`, adminUser, adminUser, filepath.ToSlash(instanceDir))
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

// agent 返回 human 插件暴露的 agent 运行时（用于造笔记）。
func (h *harness) agent(t *testing.T) *humanagent.Runtime {
	t.Helper()
	svc, ok := h.rt.GetService(pluginName)
	require.True(t, ok, "human 插件服务应已注册")
	hs, ok := svc.(*Service)
	require.True(t, ok, "human 服务类型异常: %T", svc)
	return hs.Agent()
}

// event 造一条事件。
func event(userID, messageType, groupID, text string) *core.Event {
	return &core.Event{
		Kind:        core.KindMessage,
		Type:        "message." + messageType,
		Adapter:     "testbot",
		BotID:       "bot-1",
		MessageType: messageType,
		UserID:      userID,
		GroupID:     groupID,
		MessageID:   fmt.Sprintf("m-%d", time.Now().UnixNano()),
		Message:     core.AsMessage(text),
		RawMessage:  text,
		Sender:      core.SenderInfo{UserID: userID, Nickname: userID},
	}
}

// sessionIDOfEvent 计算事件对应的会话 ID（与插件内部算法一致）。
func sessionIDOfEvent(e *core.Event) string {
	id, err := humanagent.SessionID(inboundFromEvent(e, defaultConfig()))
	if err != nil {
		return ""
	}
	return id
}

// send 投递一条消息并返回机器人回复文本。
func (h *harness) send(t *testing.T, e *core.Event) string {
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

	// 派发是同步的，这里再兜一层等待，避免将来改成异步时偶发失败。
	deadline := time.Now().Add(3 * time.Second)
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

// TestHumanNotesRequiresAdmin 验证普通成员读不到笔记。
func TestHumanNotesRequiresAdmin(t *testing.T) {
	h := newHarness(t)
	agent := h.agent(t)
	_, err := agent.AddNote(context.Background(), "fact", "PRIVATE-NOTE-MARKER", "sess-other", "")
	require.NoError(t, err)

	reply := h.send(t, event(memberUser, "private", "", ".human notes"))
	assert.Contains(t, reply, "这个操作需要管理员权限。")
	assert.NotContains(t, reply, "PRIVATE-NOTE-MARKER", "普通成员不应看到任何笔记内容")
}

// TestHumanMemoryRequiresAdmin 验证普通成员不能检索长期记忆。
func TestHumanMemoryRequiresAdmin(t *testing.T) {
	h := newHarness(t)
	reply := h.send(t, event(memberUser, "private", "", ".human memory 测试"))
	assert.Contains(t, reply, "这个操作需要管理员权限。")
}

// TestHumanReviewRequiresAdmin 验证普通成员不能触发复盘。
func TestHumanReviewRequiresAdmin(t *testing.T) {
	h := newHarness(t)
	reply := h.send(t, event(memberUser, "private", "", ".human review"))
	assert.Contains(t, reply, "这个操作需要管理员权限。")
}

// TestHumanSkillsConsolidateRequiresAdmin 验证普通成员不能整合技能库。
func TestHumanSkillsConsolidateRequiresAdmin(t *testing.T) {
	h := newHarness(t)
	reply := h.send(t, event(memberUser, "private", "", ".human consolidate --dry-run"))
	assert.Contains(t, reply, "这个操作需要管理员权限。")
}

// TestHumanNotesInGroupOnlyReturnsQuotable 验证群里只返回「能说」的笔记。
//
// 别的私聊里的笔记在群里既不能说，也不该通过「有没有」泄露存在性。
func TestHumanNotesInGroupOnlyReturnsQuotable(t *testing.T) {
	h := newHarness(t)
	agent := h.agent(t)
	_, err := agent.AddNote(context.Background(), "fact", "PRIVATE-NOTE-MARKER", "sess-someone-else", "")
	require.NoError(t, err)

	reply := h.send(t, event(adminUser, "group", "group-1", ".human notes"))
	// 先确认命令**确实执行了**（而不是压根没回复），
	// 否则「没有出现标记」这种否定断言会变成空断言。
	assert.Contains(t, reply, "没有可以在群里说的笔记。",
		"管理员在群里应收到「没有可说笔记」的回复（说明命令跑到了过滤逻辑）")
	assert.NotContains(t, reply, "PRIVATE-NOTE-MARKER", "群聊里不得出现别人的私聊笔记")
	assert.NotContains(t, reply, "笔记（", "没有可说笔记时不应泄露笔记列表")
}

// TestHumanNotesInPrivateChatCanReturnOwnNotes 验证私聊里能拿到本会话的笔记。
func TestHumanNotesInPrivateChatCanReturnOwnNotes(t *testing.T) {
	h := newHarness(t)
	agent := h.agent(t)

	// 先算出这条私聊对应的会话 ID，再按它写入笔记。
	e := event(adminUser, "private", "", ".human notes")
	sess := sessionIDOfEvent(e)
	require.NotEmpty(t, sess, "会话 ID 不应为空")
	_, err := agent.AddNote(context.Background(), "fact", "OWN-NOTE-MARKER", sess, "")
	require.NoError(t, err)

	reply := h.send(t, e)
	assert.Contains(t, reply, "OWN-NOTE-MARKER", "私聊里应能看到本会话的笔记")
}
