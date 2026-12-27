package adapteronebot

import (
	"testing"

	"github.com/wzai/wzai/core"
)

func parse(t *testing.T, raw string) *core.Event {
	t.Helper()
	bot := &core.Bot{ID: "1000", Adapter: "onebotv11", Online: true}
	ev := parseOnebotEvent([]byte(raw), bot)
	if ev == nil {
		t.Fatalf("event did not parse: %s", raw)
	}
	return ev
}

func TestParseGroupMessageArray(t *testing.T) {
	ev := parse(t, `{
		"post_type":"message","message_type":"group","sub_type":"normal",
		"time":1710000000,"self_id":1000,"user_id":2000,"group_id":3000,
		"message_id":77,"raw_message":"hi bot",
		"sender":{"user_id":2000,"nickname":"nick","card":"card","role":"admin"},
		"message":[
			{"type":"at","data":{"qq":"1000"}},
			{"type":"text","data":{"text":" hi bot"}},
			{"type":"reply","data":{"id":"66"}}
		]
	}`)
	if ev.Type != "message.group.normal" {
		t.Fatalf("Type = %q", ev.Type)
	}
	if ev.UserID != "2000" || ev.GroupID != "3000" || ev.MessageID != "77" {
		t.Fatalf("ids wrong: %+v", ev)
	}
	if ev.Sender.Role != "admin" || ev.Sender.Card != "card" {
		t.Fatalf("sender wrong: %+v", ev.Sender)
	}
	if !ev.IsToMe {
		t.Fatal("at-mention of self must set IsToMe")
	}
	if ev.QuoteID != "66" {
		t.Fatalf("QuoteID = %q", ev.QuoteID)
	}
	if ev.Message.Text() != " hi bot" {
		t.Fatalf("text = %q", ev.Message.Text())
	}
	// adapter-prefixed and bare routes must both include intermediate levels
	routes := map[string]bool{}
	for _, r := range ev.Routes {
		routes[r] = true
	}
	for _, want := range []string{"onebotv11:message.group.normal", "onebotv11:message", "message"} {
		if !routes[want] {
			t.Errorf("missing route %q (got %v)", want, ev.Routes)
		}
	}
	// raw payload stays available for adapter-specific fields
	if _, ok := ev.Raw.(map[string]any); !ok {
		t.Fatalf("Raw = %T", ev.Raw)
	}
}

func TestParseSelfMessageIsDropped(t *testing.T) {
	bot := &core.Bot{ID: "1000", Adapter: "onebotv11"}
	ev := parseOnebotEvent([]byte(`{"post_type":"message","message_type":"group",
		"self_id":1000,"user_id":1000,"group_id":3000,"message_id":1,
		"message":[{"type":"text","data":{"text":"own"}}]}`), bot)
	if ev != nil {
		t.Fatal("self-mirrored message must be dropped")
	}
}

func TestParsePokeNotice(t *testing.T) {
	ev := parse(t, `{"post_type":"notice","notice_type":"notify","sub_type":"poke",
		"self_id":1000,"user_id":2000,"group_id":3000,"target_id":1000}`)
	if ev.Kind != core.KindNotice || ev.Type != "notice.notify.poke" {
		t.Fatalf("kind/type = %s/%s", ev.Kind, ev.Type)
	}
	if !ev.IsToMe || len(ev.At) != 1 || ev.At[0] != "1000" {
		t.Fatalf("poke target not normalized: At=%v IsToMe=%v", ev.At, ev.IsToMe)
	}
}

func TestParseRequest(t *testing.T) {
	ev := parse(t, `{"post_type":"request","request_type":"group","sub_type":"invite",
		"self_id":1000,"user_id":2000,"group_id":3000,"flag":"abc","comment":"join"}`)
	if ev.Kind != core.KindRequest || ev.Flag != "abc" || ev.Comment != "join" {
		t.Fatalf("request wrong: %+v", ev)
	}
}

func TestCQStringParsing(t *testing.T) {
	segs, text, ok := parseCQString("[CQ:at,qq=1000] hello[CQ:image,file=a.png,url=https://x/y?a=1]")
	if !ok {
		t.Fatal("cq parse failed")
	}
	if len(segs) != 3 {
		t.Fatalf("segments = %+v", segs)
	}
	if segs[0].Type != "at" || segs[0].Data["qq"] != "1000" {
		t.Fatalf("at segment wrong: %+v", segs[0])
	}
	if segs[2].Type != "image" || segs[2].Data["file"] != "a.png" {
		t.Fatalf("image segment wrong: %+v", segs[2])
	}
	if text != " hello" {
		t.Fatalf("text = %q", text)
	}
}

func TestToOnebotMessage(t *testing.T) {
	m := core.AsMessage([]core.Segment{
		core.S.At("123"),
		core.S.Text("hi"),
		core.S.ImageBytes([]byte("abc"), "image/png"),
	})
	out := toOnebotMessage(m)
	if len(out) != 3 {
		t.Fatalf("out = %+v", out)
	}
	if out[0]["data"].(map[string]any)["qq"] != "123" {
		t.Fatalf("at data wrong: %+v", out[0])
	}
	file, _ := out[2]["data"].(map[string]any)["file"].(string)
	if file != "base64://YWJj" {
		t.Fatalf("expected base64 payload, got %q", file)
	}
}

func TestValidateConfig(t *testing.T) {
	def, ok := core.GetAdapterDefinition("onebotv11")
	if !ok {
		t.Fatal("adapter not registered")
	}
	if err := def.ValidateConfig(map[string]any{}); err == nil {
		t.Fatal("empty config must fail validation")
	}
	if err := def.ValidateConfig(map[string]any{
		"instances": []any{map[string]any{"protocol": "bogus", "port": 1}},
	}); err == nil {
		t.Fatal("unknown protocol must fail validation")
	}
	if err := def.ValidateConfig(map[string]any{
		"instances": []any{map[string]any{"protocol": "ws-reverse", "host": "127.0.0.1", "port": 3001}},
	}); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}
