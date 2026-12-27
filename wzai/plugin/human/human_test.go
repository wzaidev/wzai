package human

import (
	"strings"
	"testing"
	"time"

	"github.com/wzai/wzai/core"
	humanagent "github.com/wzai/wzai/pkg/agent"
)

func TestParseConfig(t *testing.T) {
	cfg := parseConfig(nil)
	if !cfg.Enabled || cfg.InstanceDir != "human" || cfg.MaxImageBytes != 8<<20 {
		t.Fatalf("默认配置异常: %+v", cfg)
	}

	cfg = parseConfig(map[string]any{
		"enabled":         false,
		"instance_dir":    "  data/agent  ",
		"resource_dir":    "  res  ",
		"disable_webui":   true,
		"ignore_self":     false,
		"fetch_images":    false,
		"max_image_bytes": float64(1024),
		"operators":       []any{"onebotv11:42", "  ", 7},
	})
	if cfg.Enabled || cfg.InstanceDir != "data/agent" || cfg.ResourceDir != "res" ||
		!cfg.DisableWebUI || cfg.IgnoreSelf || cfg.FetchImages || cfg.MaxImageBytes != 1024 {
		t.Fatalf("解析配置异常: %+v", cfg)
	}
	if len(cfg.Operators) != 1 || cfg.Operators[0] != "onebotv11:42" {
		t.Fatalf("操作员解析异常: %+v", cfg.Operators)
	}
}

func TestOwnerSet(t *testing.T) {
	set := ownerSet([]any{"42", 7, float64(123456789)})
	for _, id := range []string{"42", "7", "123456789"} {
		if _, ok := set[id]; !ok {
			t.Fatalf("owner %s 缺失: %+v", id, set)
		}
	}
}

func TestInboundFromEvent(t *testing.T) {
	event := &core.Event{
		Kind:       core.KindMessage,
		Type:       "message.group",
		Adapter:    "OneBotV11",
		BotID:      "10001",
		UserID:     "42",
		GroupID:    "888",
		GroupName:  "测试群",
		MessageID:  "m1",
		Sender:     core.SenderInfo{UserID: "42", Nickname: "小明", Card: "明"},
		At:         []string{"10001"},
		QuoteID:    "m0",
		Time:       time.Now().Unix(),
		Message:    core.AsMessage("你好"),
		RawMessage: "你好",
	}
	msg := inboundFromEvent(event, defaultConfig())
	if msg.Adapter != "onebotv11" || msg.BotID != "10001" || msg.UserID != "42" {
		t.Fatalf("身份字段异常: %+v", msg)
	}
	if msg.UserName != "明" || msg.CardName != "明" {
		t.Fatalf("昵称字段异常: %+v", msg)
	}
	if msg.Text != "你好" || msg.ReplyTo != "m0" {
		t.Fatalf("内容字段异常: %+v", msg)
	}
	if !msg.Mentioned {
		t.Fatal("应识别为 @机器人")
	}
	if msg.Timestamp.IsZero() {
		t.Fatal("时间戳不应为零")
	}
}

func TestInboundFromEvent_Fallbacks(t *testing.T) {
	event := &core.Event{
		Kind:       core.KindMessage,
		Adapter:    "stdin",
		UserID:     "u1",
		RawMessage: "纯文本兜底",
	}
	msg := inboundFromEvent(event, defaultConfig())
	if msg.Text != "纯文本兜底" {
		t.Fatalf("无 Message 时应回退 RawMessage: %+v", msg)
	}
	if msg.UserName != "u1" {
		t.Fatalf("无昵称时应回退 UserID: %+v", msg)
	}
}

func TestInboundFromEvent_ImageAttachment(t *testing.T) {
	event := &core.Event{
		Kind:    core.KindMessage,
		Adapter: "onebotv11",
		UserID:  "42",
		Message: &core.Message{Segments: []core.Segment{
			{Type: "image", Attach: &core.Attachment{Data: []byte("png"), Mime: "image/png", Name: "a.png"}},
		}},
	}
	msg := inboundFromEvent(event, defaultConfig())
	if len(msg.Images) != 1 || string(msg.Images[0].Data) != "png" || msg.Images[0].Mime != "image/png" {
		t.Fatalf("图片附件解析异常: %+v", msg.Images)
	}
}

func TestSessionIDStable(t *testing.T) {
	event := &core.Event{
		Kind:    core.KindMessage,
		Adapter: "onebotv11",
		BotID:   "10001",
		UserID:  "42",
		GroupID: "888",
	}
	id1 := sessionIDOf(inboundFromEvent(event, defaultConfig()))
	id2 := sessionIDOf(inboundFromEvent(event, defaultConfig()))
	if id1 == "" || id1 != id2 {
		t.Fatalf("会话 ID 应稳定非空: %q vs %q", id1, id2)
	}
}

// sessionIDOf 暴露 SessionID 便于测试。
func sessionIDOf(msg humanagent.InboundMessage) string {
	id, err := humanagent.SessionID(msg)
	if err != nil {
		return ""
	}
	return id
}

func TestParseWhen(t *testing.T) {
	now := time.Now()
	// HH:MM 总是未来时间。
	t1, err := parseWhen("00:01")
	if err != nil {
		t.Fatalf("parseWhen(HH:MM) 失败: %v", err)
	}
	if !t1.After(now.Add(-time.Minute)) {
		t.Fatalf("HH:MM 应解析为未来时间: %v", t1)
	}
	// 绝对时间。
	t2, err := parseWhen("2030-01-02 08:30")
	if err != nil {
		t.Fatalf("parseWhen(绝对时间) 失败: %v", err)
	}
	if t2.Month() != time.January || t2.Day() != 2 || t2.Hour() != 8 {
		t.Fatalf("绝对时间解析异常: %v", t2)
	}
	if _, err := parseWhen("明天下午"); err == nil {
		t.Fatal("无法识别的格式应报错")
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("你好世界", 2); got != "你好…" {
		t.Fatalf("truncate 异常: %q", got)
	}
	if got := truncate("  ok  ", 10); got != "ok" {
		t.Fatalf("truncate 应去除空白: %q", got)
	}
	if !strings.HasSuffix(truncate("abcdef", 3), "…") {
		t.Fatal("超长应带省略号")
	}
}
