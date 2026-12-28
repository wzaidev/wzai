package adaptergooq

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wzai/wzai/core"
	gooqevent "github.com/wzaidev/gooq/event"
	gooqmessage "github.com/wzaidev/gooq/message"
)

func TestConvertGroupMessageEventRolesAndSegments(t *testing.T) {
	bot := &core.Bot{ID: "1000", Adapter: "gooq", Online: true}
	uin1000 := int64(1000)
	uid1000 := "uid-1000"
	replyName := "alice"
	msg := &gooqmessage.BotIncomingMessage{
		Scene:     gooqmessage.MessageSceneGroup,
		PeerUIN:   3000,
		SenderUIN: 2000,
		Sequence:  77,
		Timestamp: 1710000000,
		ExtraInfo: &gooqmessage.ExtraInfo{
			Nick: "nick", GroupCard: "card", Role: gooqmessage.GroupMemberRoleOwner,
		},
		Segments: []gooqmessage.IncomingSegment{
			&gooqmessage.IncomingText{Text: "hello"},
			&gooqmessage.IncomingMention{UIN: &uin1000, UID: &uid1000, Name: "@bot"},
			&gooqmessage.IncomingImage{FileID: "img-file", Width: 100, Height: 200, Summary: "[图片]"},
			&gooqmessage.IncomingReply{Sequence: 66, SenderUIN: 2001, SenderName: &replyName, Timestamp: 1709999999},
			&gooqmessage.IncomingFace{FaceID: 14, Summary: "[微笑]"},
		},
	}
	ev := convertMessageEvent(gooqevent.MessageReceiveEvent{Message: msg}, bot, 1710000999)
	if ev == nil {
		t.Fatal("event is nil")
	}
	if ev.Kind != core.KindMessage || ev.Type != "message.group" || ev.MessageType != "group" {
		t.Fatalf("kind/type = %s/%s/%s", ev.Kind, ev.Type, ev.MessageType)
	}
	if ev.Adapter != "gooq" || ev.BotID != "1000" || ev.Bot != bot {
		t.Fatalf("adapter/bot = %+v", ev)
	}
	if ev.Time != 1710000000 {
		t.Fatalf("Time = %d, want seconds", ev.Time)
	}
	if ev.UserID != "2000" || ev.GroupID != "3000" || ev.MessageID != "77" {
		t.Fatalf("ids = user %q group %q message %q", ev.UserID, ev.GroupID, ev.MessageID)
	}
	if ev.Sender.UserID != "2000" || ev.Sender.Nickname != "nick" || ev.Sender.Card != "card" || ev.Sender.Role != "owner" {
		t.Fatalf("sender = %+v", ev.Sender)
	}
	if ev.QuoteID != "66" || len(ev.At) != 1 || ev.At[0] != "1000" || !ev.IsToMe {
		t.Fatalf("quote/at/toMe = %q %v %v", ev.QuoteID, ev.At, ev.IsToMe)
	}
	if ev.Message == nil || ev.Message.Text() != "hello" {
		t.Fatalf("message = %+v", ev.Message)
	}
	types := map[string]core.Segment{}
	for _, seg := range ev.Message.Segments {
		types[seg.Type] = seg
	}
	if types["at"].Data["qq"] != "1000" || types["at"].Data["display"] != "@bot" {
		t.Fatalf("at segment = %+v", types["at"])
	}
	if types["image"].Data["file"] != "img-file" || types["image"].Data["width"] != "100" || types["image"].Attach == nil || types["image"].Attach.ID != "img-file" {
		t.Fatalf("image segment = %+v", types["image"])
	}
	if types["reply"].Data["id"] != "66" || types["reply"].Data["seq"] != "66" || types["reply"].Data["user_id"] != "2001" {
		t.Fatalf("reply segment = %+v", types["reply"])
	}
	if types["face"].Data["id"] != "14" {
		t.Fatalf("face segment = %+v", types["face"])
	}
	if !strings.Contains(ev.RawMessage, "hello") {
		t.Fatalf("raw message = %q", ev.RawMessage)
	}
	routes := map[string]bool{}
	for _, r := range ev.Routes {
		routes[r] = true
	}
	for _, want := range []string{"gooq:message.group", "gooq:message", "message"} {
		if !routes[want] {
			t.Errorf("missing route %q in %v", want, ev.Routes)
		}
	}
}

func TestConvertGroupMessageRoles(t *testing.T) {
	bot := &core.Bot{ID: "1000", Adapter: "gooq"}
	cases := []struct {
		role gooqmessage.GroupMemberRole
		want string
	}{
		{gooqmessage.GroupMemberRoleOwner, "owner"},
		{gooqmessage.GroupMemberRoleAdmin, "admin"},
		{gooqmessage.GroupMemberRoleMember, "member"},
	}
	for _, tc := range cases {
		msg := &gooqmessage.BotIncomingMessage{
			Scene: gooqmessage.MessageSceneGroup, PeerUIN: 3000, SenderUIN: 2000, Sequence: 1, Timestamp: 1710000000,
			ExtraInfo: &gooqmessage.ExtraInfo{Role: tc.role},
		}
		ev := convertMessageEvent(gooqevent.MessageReceiveEvent{Message: msg}, bot, 0)
		if ev.Sender.Role != tc.want {
			t.Errorf("role %v => %q, want %q", tc.role, ev.Sender.Role, tc.want)
		}
	}
	// Missing ExtraInfo still yields member rather than empty.
	msg := &gooqmessage.BotIncomingMessage{Scene: gooqmessage.MessageSceneGroup, PeerUIN: 3000, SenderUIN: 2000, Sequence: 1}
	if ev := convertMessageEvent(gooqevent.MessageReceiveEvent{Message: msg}, bot, 0); ev.Sender.Role != "member" {
		t.Fatalf("nil extra role = %q", ev.Sender.Role)
	}
}

func TestConvertPrivateMessageAndMillisecondTimestamp(t *testing.T) {
	bot := &core.Bot{ID: "1000", Adapter: "gooq"}
	msg := &gooqmessage.BotIncomingMessage{
		Scene:     gooqmessage.MessageSceneFriend,
		PeerUIN:   2000,
		SenderUIN: 2000,
		Sequence:  12,
		Timestamp: 1710000000123, // milliseconds must be normalized
		ExtraInfo: &gooqmessage.ExtraInfo{Nick: "friend"},
		Segments:  []gooqmessage.IncomingSegment{&gooqmessage.IncomingText{Text: "hi"}},
	}
	ev := convertMessageEvent(gooqevent.MessageReceiveEvent{Message: msg}, bot, 0)
	if ev == nil || ev.Type != "message.private" || ev.MessageType != "private" {
		t.Fatalf("event = %+v", ev)
	}
	if ev.GroupID != "" || ev.UserID != "2000" || ev.GroupName != "" {
		t.Fatalf("private ids = group %q user %q", ev.GroupID, ev.UserID)
	}
	if ev.Time != 1710000000 {
		t.Fatalf("Time = %d, want millisecond conversion to seconds", ev.Time)
	}
	if ev.Sender.Role != "" || ev.Sender.Nickname != "friend" {
		t.Fatalf("private sender = %+v", ev.Sender)
	}
	if ev.Message.Text() != "hi" {
		t.Fatalf("text = %q", ev.Message.Text())
	}
	// Self message conversion itself succeeds; handler drops it.
	if ev.UserID != "2000" {
		t.Fatal("unexpected sender")
	}
}

func TestConvertAtAllIsNotToMe(t *testing.T) {
	bot := &core.Bot{ID: "1000", Adapter: "gooq"}
	msg := &gooqmessage.BotIncomingMessage{
		Scene: gooqmessage.MessageSceneGroup, PeerUIN: 3000, SenderUIN: 2000, Sequence: 3, Timestamp: 1710000000,
		Segments: []gooqmessage.IncomingSegment{
			&gooqmessage.IncomingMention{Name: "@全体成员"},
		},
	}
	ev := convertMessageEvent(gooqevent.MessageReceiveEvent{Message: msg}, bot, 0)
	if ev == nil || ev.Sender.Role != "member" {
		t.Fatalf("event = %+v", ev)
	}
	if len(ev.At) != 1 || ev.At[0] != "all" || ev.IsToMe {
		t.Fatalf("at = %v toMe = %v", ev.At, ev.IsToMe)
	}
}

func TestConvertNoticesAndRequests(t *testing.T) {
	op := int64(4000)
	recall := convertRecallEvent(gooqevent.MessageRecallEvent{
		Scene: gooqmessage.MessageSceneGroup, PeerUIN: 3000, MessageSeq: 88, SenderUIN: 2000, OperatorUIN: 4000,
	})
	if recall.Kind != core.KindNotice || recall.Type != "notice.group.recall" || recall.GroupID != "3000" || recall.UserID != "2000" || recall.OperatorID != "4000" || recall.MessageID != "88" {
		t.Fatalf("group recall = %+v", recall)
	}
	friendRecall := convertRecallEvent(gooqevent.MessageRecallEvent{
		Scene: gooqmessage.MessageSceneFriend, PeerUIN: 2000, MessageSeq: 9, SenderUIN: 2000,
	})
	if friendRecall.Type != "notice.friend.recall" || friendRecall.GroupID != "" || friendRecall.MessageID != "9" {
		t.Fatalf("friend recall = %+v", friendRecall)
	}

	poke := convertGroupNudgeEvent(gooqevent.GroupNudgeEvent{GroupUIN: 3000, SenderUIN: 2000, ReceiverUIN: 1000, DisplayAction: "戳一戳"})
	if poke.Type != "notice.group.poke" || poke.GroupID != "3000" || poke.UserID != "2000" || len(poke.At) != 1 || poke.At[0] != "1000" {
		t.Fatalf("group poke = %+v", poke)
	}
	friendPoke := convertFriendNudgeEvent(gooqevent.FriendNudgeEvent{UserUIN: 2000, IsSelfReceive: true})
	if friendPoke.Type != "notice.friend.poke" || friendPoke.UserID != "2000" || !friendPoke.IsToMe {
		t.Fatalf("friend poke = %+v", friendPoke)
	}
	if self := convertFriendNudgeEvent(gooqevent.FriendNudgeEvent{UserUIN: 2000, IsSelfSend: true}); self != nil {
		t.Fatalf("self friend poke should be dropped, got %+v", self)
	}

	inc := convertGroupMemberIncreaseEvent(gooqevent.GroupMemberIncreaseEvent{
		GroupUIN: 3000, UserUIN: 2000, OperatorUIN: &op,
	})
	if inc.Type != "notice.group.increase" || inc.GroupID != "3000" || inc.UserID != "2000" || inc.OperatorID != "4000" {
		t.Fatalf("increase = %+v", inc)
	}
	dec := convertGroupMemberDecreaseEvent(gooqevent.GroupMemberDecreaseEvent{
		GroupUIN: 3000, UserUIN: 2000, OperatorUIN: &op,
	})
	if dec.Type != "notice.group.decrease" || dec.GroupID != "3000" || dec.UserID != "2000" || dec.OperatorID != "4000" {
		t.Fatalf("decrease = %+v", dec)
	}
	admin := convertGroupAdminChangeEvent(gooqevent.GroupAdminChangeEvent{GroupUIN: 3000, UserUIN: 2000, OperatorUIN: 4000, IsSet: true})
	if admin.Type != "notice.group.admin" || admin.SubType != "set" {
		t.Fatalf("admin change = %+v", admin)
	}
	req := convertGroupJoinRequestEvent(gooqevent.GroupJoinRequestEvent{GroupUIN: 3000, NotificationSeq: 5, InitiatorUIN: 2000, Comment: "let me in"})
	if req.Kind != core.KindRequest || req.Type != "request.group.add" || req.GroupID != "3000" || req.UserID != "2000" || req.Flag != "5" {
		t.Fatalf("group request = %+v", req)
	}
	fReq := convertFriendRequestEvent(gooqevent.FriendRequestEvent{InitiatorUIN: 2000, Comment: "hi"})
	if fReq.Kind != core.KindRequest || fReq.Type != "request.friend" || fReq.UserID != "2000" {
		t.Fatalf("friend request = %+v", fReq)
	}
}

func TestToOutgoingSegmentsMapping(t *testing.T) {
	msg := core.AsMessage([]core.Segment{
		core.S.At("123"),
		core.S.Text(" hi"),
		core.S.Text(""),
		core.S.Reply("88"),
		core.S.ImageBytes([]byte("abc"), "image/png"),
		core.S.AtAll(),
		core.S.Face("14"),
	})
	segs, err := toOutgoingSegments(msg)
	if err != nil {
		t.Fatalf("toOutgoingSegments failed: %v", err)
	}
	if len(segs) != 6 {
		t.Fatalf("segments len = %d: %#v", len(segs), segs)
	}
	mention, ok := segs[0].(gooqmessage.OutgoingMention)
	if !ok || mention.UIN == nil || *mention.UIN != 123 || mention.Name != "123" {
		t.Fatalf("mention = %#v", segs[0])
	}
	text, ok := segs[1].(gooqmessage.OutgoingText)
	if !ok || text.Text != " hi" {
		t.Fatalf("text = %#v", segs[1])
	}
	reply, ok := segs[2].(gooqmessage.OutgoingReply)
	if !ok || reply.Sequence != 88 {
		t.Fatalf("reply = %#v", segs[2])
	}
	image, ok := segs[3].(gooqmessage.OutgoingImage)
	if !ok || image.Format != gooqmessage.ImageFormatPNG || image.Summary != "[图片]" || image.Raw == nil {
		t.Fatalf("image = %#v", segs[3])
	}
	all, ok := segs[4].(gooqmessage.OutgoingMention)
	if !ok || all.UIN != nil || all.Name != "全体成员" {
		t.Fatalf("at all = %#v", segs[4])
	}
	face, ok := segs[5].(gooqmessage.OutgoingFace)
	if !ok || face.FaceID != 14 {
		t.Fatalf("face = %#v", segs[5])
	}

	// Reply id with legacy "seq:rand" form uses the sequence prefix.
	replyMsg := core.AsMessage([]core.Segment{
		{Type: "reply", Data: map[string]string{"id": "99:123"}},
		core.S.Text("x"),
	})
	segs, err = toOutgoingSegments(replyMsg)
	if err != nil || segs[0].(gooqmessage.OutgoingReply).Sequence != 99 {
		t.Fatalf("legacy reply mapping = %#v, %v", segs, err)
	}

	// Unsupported segment types fail explicitly.
	if _, err := toOutgoingSegments(core.AsMessage([]core.Segment{core.S.Record("x")})); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unsupported segment error = %v", err)
	}
	if _, err := toOutgoingSegments(core.AsMessage([]core.Segment{core.S.At("not-a-number")})); err == nil {
		t.Fatal("bad at target should fail")
	}
	if _, err := toOutgoingSegments(&core.Message{}); err == nil {
		t.Fatal("empty message should fail")
	}
}

func TestSendRoutingAndRecallErrors(t *testing.T) {
	ctx := context.Background()
	fake := &fakeClient{sendResult: gooqmessage.BotOutgoingMessageResult{Sequence: 42}}
	sent, err := sendMessage(ctx, fake, core.MessageTarget{Type: "group", GroupID: "999"}, core.AsMessage("hello"))
	if err != nil || sent.MessageID != "42" {
		t.Fatalf("group send = %+v, %v", sent, err)
	}
	if len(fake.groupSends) != 1 || fake.groupSends[0].id != 999 || len(fake.friendSends) != 0 {
		t.Fatalf("group routing wrong: group=%+v friend=%+v", fake.groupSends, fake.friendSends)
	}
	if _, ok := fake.groupSends[0].segments[0].(gooqmessage.OutgoingText); !ok {
		t.Fatalf("group segment = %#v", fake.groupSends[0].segments[0])
	}

	sent, err = sendMessage(ctx, fake, core.MessageTarget{Type: "private", UserID: "2000"}, core.AsMessage("hi"))
	if err != nil || sent.MessageID != "42" {
		t.Fatalf("private send = %+v, %v", sent, err)
	}
	if len(fake.friendSends) != 1 || fake.friendSends[0].id != 2000 {
		t.Fatalf("private routing wrong: %+v", fake.friendSends)
	}

	// Empty target type infers group/private from ids.
	if _, err := sendMessage(ctx, fake, core.MessageTarget{GroupID: "999"}, core.AsMessage("x")); err != nil {
		t.Fatalf("inferred group send failed: %v", err)
	}
	if _, err := sendMessage(ctx, fake, core.MessageTarget{UserID: "2000"}, core.AsMessage("x")); err != nil {
		t.Fatalf("inferred private send failed: %v", err)
	}

	// ClientSequence fallback when server sequence is zero.
	cs := int64(55)
	fake2 := &fakeClient{sendResult: gooqmessage.BotOutgoingMessageResult{ClientSequence: &cs}}
	sent, err = sendMessage(ctx, fake2, core.MessageTarget{Type: "group", GroupID: "999"}, core.AsMessage("x"))
	if err != nil || sent.MessageID != "55" {
		t.Fatalf("client sequence fallback = %+v, %v", sent, err)
	}

	// Errors propagate unwrapped to the caller via errors.Is.
	sentinel := errors.New("network down")
	fakeErr := &fakeClient{sendErr: sentinel}
	if _, err := sendMessage(ctx, fakeErr, core.MessageTarget{Type: "group", GroupID: "999"}, core.AsMessage("x")); !errors.Is(err, sentinel) {
		t.Fatalf("send error = %v, want sentinel", err)
	}
	if _, err := sendMessage(ctx, fake, core.MessageTarget{Type: "group", GroupID: "bad"}, core.AsMessage("x")); err == nil {
		t.Fatal("bad group id should fail")
	}
	if _, err := sendMessage(ctx, fake, core.MessageTarget{Type: "channel", GroupID: "999"}, core.AsMessage("x")); err == nil {
		t.Fatal("unsupported target type should fail")
	}
	if _, err := sendMessage(ctx, nil, core.MessageTarget{Type: "group", GroupID: "999"}, core.AsMessage("x")); err == nil {
		t.Fatal("nil client should fail")
	}

	if err := recallMessage(ctx, fake, "42", "999", ""); err != nil {
		t.Fatalf("group recall failed: %v", err)
	}
	if len(fake.groupRecalls) != 1 || fake.groupRecalls[0].id != 999 || fake.groupRecalls[0].seq != 42 {
		t.Fatalf("group recall = %+v", fake.groupRecalls)
	}
	if err := recallMessage(ctx, fake, "43", "", "2000"); err != nil {
		t.Fatalf("friend recall failed: %v", err)
	}
	if len(fake.friendRecalls) != 1 || fake.friendRecalls[0].id != 2000 || fake.friendRecalls[0].seq != 43 {
		t.Fatalf("friend recall = %+v", fake.friendRecalls)
	}
	if err := recallMessage(ctx, fake, "42", "", ""); err == nil {
		t.Fatal("recall without peer should fail")
	}
	if err := recallMessage(ctx, fake, "bad", "999", ""); err == nil {
		t.Fatal("invalid message id should fail")
	}
	fakeRecallErr := &fakeClient{recallErr: sentinel}
	if err := recallMessage(ctx, fakeRecallErr, "42", "999", ""); !errors.Is(err, sentinel) {
		t.Fatalf("recall error = %v, want sentinel", err)
	}
}
