package agent

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/paths"
	"github.com/maibot/maibot/internal/platformio"
)

func TestToSessionMessage_Group(t *testing.T) {
	now := time.Now()
	msg, err := toSessionMessage(InboundMessage{
		Adapter:   "onebotv11",
		BotID:     "10001",
		UserID:    "42",
		UserName:  "小明",
		CardName:  "明",
		GroupID:   "888",
		GroupName: "测试群",
		MessageID: "m1",
		Text:      "你好",
		At:        []string{"10001"},
		ReplyTo:   "m0",
		Timestamp: now,
	}, "onebotv11")
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if msg.Platform != "onebotv11" || msg.MessageInfo.GroupInfo == nil {
		t.Fatalf("平台/群信息异常: %+v", msg)
	}
	if msg.MessageInfo.GroupInfo.GroupID != "888" || msg.MessageInfo.GroupInfo.GroupName != "测试群" {
		t.Fatalf("群信息异常: %+v", msg.MessageInfo.GroupInfo)
	}
	if msg.MessageInfo.UserInfo.UserID != "42" || msg.MessageInfo.UserInfo.UserCardname == nil {
		t.Fatalf("用户信息异常: %+v", msg.MessageInfo.UserInfo)
	}
	if !msg.IsMentioned || !msg.IsAt {
		t.Fatalf("应识别为 @机器人: %+v", msg)
	}
	if msg.ReplyTo == nil || *msg.ReplyTo != "m0" {
		t.Fatalf("引用消息异常: %+v", msg.ReplyTo)
	}
	want, _ := datamodel.CalculateSessionID("onebotv11", "42", "888", "10001", "")
	if msg.SessionID != want {
		t.Fatalf("session_id = %s，期望 %s", msg.SessionID, want)
	}
	if msg.ProcessedPlainText == nil || *msg.ProcessedPlainText != "你好" {
		t.Fatalf("纯文本异常: %+v", msg.ProcessedPlainText)
	}
}

func TestToSessionMessage_Private(t *testing.T) {
	msg, err := toSessionMessage(InboundMessage{
		Adapter: "onebotv11", BotID: "10001", UserID: "42", Text: "hi",
	}, "onebotv11")
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if msg.MessageInfo.GroupInfo != nil {
		t.Fatal("私聊不应有群信息")
	}
	if msg.SessionID == "" || msg.MessageID == "" {
		t.Fatalf("session/message id 不应为空: %+v", msg)
	}
}

func TestToSessionMessage_RequiresTarget(t *testing.T) {
	if _, err := toSessionMessage(InboundMessage{Adapter: "onebotv11"}, "onebotv11"); err == nil {
		t.Fatal("缺少 user/group 应报错")
	}
}

// fakeSender 记录出站消息。
//
// 内核可能在后台线程里投递消息，因此用互斥锁保护切片 ——
// 否则 go test -race 会报数据竞争，而且这类竞争往往是间歇性的。
type fakeSender struct {
	mu  sync.Mutex
	got []OutboundMessage
}

func (f *fakeSender) Send(_ context.Context, _ Target, msg OutboundMessage) (string, error) {
	f.mu.Lock()
	f.got = append(f.got, msg)
	f.mu.Unlock()
	return "sent-1", nil
}

// sent 返回已记录的出站消息副本。
func (f *fakeSender) sent() []OutboundMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]OutboundMessage(nil), f.got...)
}

func TestBridgeDriverRoutesBySession(t *testing.T) {
	sender := &fakeSender{}
	d := newBridgeDriver("OneBotV11", "10001", sender)
	desc := d.Descriptor()
	if desc.Platform != "onebotv11" || desc.AccountID != "10001" {
		t.Fatalf("驱动描述异常: %+v", desc)
	}

	d.rememberTarget("sess-group", Target{Adapter: "onebotv11", BotID: "10001", GroupID: "888"})
	d.rememberTarget("sess-private", Target{Adapter: "onebotv11", BotID: "10001", UserID: "42"})

	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.TextComponent{Text: "第一段"})
	seq.Add(&datamodel.TextComponent{Text: "第二段"})
	id, err := d.SendOutbound(context.Background(), "sess-group", seq.Components, platformio.OutboundOptions{ReplyTo: "m0"})
	if err != nil {
		t.Fatalf("发送失败: %v", err)
	}
	got := sender.sent()
	if id != "sent-1" || len(got) != 2 {
		t.Fatalf("发送结果异常: id=%s got=%+v", id, got)
	}
	if got[0].Text != "第一段" || got[0].ReplyTo != "m0" {
		t.Fatalf("第一段应携带引用: %+v", got[0])
	}
	if got[1].ReplyTo != "" {
		t.Fatalf("后续分段不应重复引用: %+v", got[1])
	}

	// 图片走二进制。
	sender.mu.Lock()
	sender.got = nil
	sender.mu.Unlock()
	imgSeq := datamodel.NewMessageSequence()
	imgSeq.Add(&datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: []byte("png")}})
	if _, err := d.SendOutbound(context.Background(), "sess-private", imgSeq.Components, platformio.OutboundOptions{}); err != nil {
		t.Fatalf("图片发送失败: %v", err)
	}
	got = sender.sent()
	if len(got) != 1 || string(got[0].ImageData) != "png" {
		t.Fatalf("图片消息异常: %+v", got)
	}

	// 未登记会话应失败关闭。
	if _, err := d.SendOutbound(context.Background(), "unknown", seq.Components, platformio.OutboundOptions{}); err == nil {
		t.Fatal("未知会话应报错")
	}
}

func TestBridgeDriverStopClearsTargets(t *testing.T) {
	d := newBridgeDriver("onebotv11", "1", &fakeSender{})
	d.rememberTarget("s", Target{Adapter: "onebotv11"})
	if err := d.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.targetFor("s"); ok {
		t.Fatal("Stop 后应清空目标映射")
	}
}

func TestPrepareInstanceDir(t *testing.T) {
	// 清掉新旧两个变量，确保本用例从「什么都没设」的状态开始。
	t.Setenv(EnvInstanceDir, "")
	t.Setenv(legacyEnvInstanceDir, "")
	dir := t.TempDir()
	if err := prepareInstanceDir(dir); err != nil {
		t.Fatalf("设置实例目录失败: %v", err)
	}
	// 新名必须被写入（新名优先，且这是用户唯一需要认的名字）。
	got := os.Getenv(EnvInstanceDir)
	if got == "" {
		t.Fatalf("实例目录环境变量 %s 未设置", EnvInstanceDir)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("实例目录应为绝对路径: %q", got)
	}
	// paths 真正读取的那个变量也必须拿到同一个目录。
	if pathsValue := os.Getenv(paths.InstanceDirectoryEnv); pathsValue != got {
		t.Fatalf("paths 读取的 %s 应与 %s 一致: %q vs %q",
			paths.InstanceDirectoryEnv, EnvInstanceDir, pathsValue, got)
	}
}
