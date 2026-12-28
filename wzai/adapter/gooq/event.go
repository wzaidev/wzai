package adaptergooq

import (
	"strconv"
	"strings"
	"time"

	"github.com/wzai/wzai/core"
	"github.com/wzaidev/gooq/event"
	"github.com/wzaidev/gooq/message"
)

// normalizeUnixSeconds guarantees core.Event.Time is Unix seconds even when a
// source value is accidentally milliseconds (or finer).
func normalizeUnixSeconds(ts int64) int64 {
	if ts <= 0 {
		return ts
	}
	for i := 0; i < 3 && ts > 100_000_000_000; i++ {
		ts /= 1000
	}
	return ts
}

func eventTime(unixSeconds, now int64) int64 {
	if ts := normalizeUnixSeconds(unixSeconds); ts > 0 {
		return ts
	}
	if ts := normalizeUnixSeconds(now); ts > 0 {
		return ts
	}
	return time.Now().Unix()
}

func roleFromGooq(role message.GroupMemberRole) string {
	switch role {
	case message.GroupMemberRoleOwner:
		return "owner"
	case message.GroupMemberRoleAdmin:
		return "admin"
	case message.GroupMemberRoleMember:
		return "member"
	default:
		return "member"
	}
}

func uinString(uin int64) string {
	if uin <= 0 {
		return ""
	}
	return strconv.FormatInt(uin, 10)
}

// convertMessageEvent converts a gooq MessageReceiveEvent into a core.Event.
// Group messages always carry sender role owner/admin/member so permission
// checks such as `.group manage` work without decoding Raw.
func convertMessageEvent(e event.MessageReceiveEvent, bot *core.Bot, now int64) *core.Event {
	msg := e.Message
	if msg == nil {
		return nil
	}
	botID := ""
	var botPtr *core.Bot
	if bot != nil {
		botID = bot.ID
		botPtr = bot
	}
	messageType := "private"
	groupID := ""
	switch msg.Scene {
	case message.MessageSceneGroup:
		messageType = "group"
		groupID = uinString(msg.PeerUIN)
	case message.MessageSceneFriend:
		messageType = "private"
	case message.MessageSceneTemp:
		messageType = "private"
		groupID = uinString(msg.PeerUIN)
	}

	senderUIN := msg.SenderUIN
	if senderUIN <= 0 && messageType == "private" {
		senderUIN = msg.PeerUIN
	}
	userID := uinString(senderUIN)
	nickname := ""
	card := ""
	role := ""
	if msg.ExtraInfo != nil {
		nickname = msg.ExtraInfo.Nick
		card = msg.ExtraInfo.GroupCard
		if messageType == "group" {
			role = roleFromGooq(msg.ExtraInfo.Role)
		}
	} else if messageType == "group" {
		role = "member"
	}

	coreMsg := convertIncomingMessage(msg)
	messageID := ""
	if msg.Sequence > 0 {
		messageID = strconv.FormatInt(msg.Sequence, 10)
	} else if msg.ClientSequence > 0 {
		messageID = strconv.FormatInt(msg.ClientSequence, 10)
	}
	quoteID := coreMsg.QuoteID()
	at := coreMsg.AtOf()
	isToMe := false
	if botID != "" {
		for _, target := range at {
			if target == botID {
				isToMe = true
				break
			}
		}
	}
	return &core.Event{
		Kind:        core.KindMessage,
		Type:        "message." + messageType,
		Routes:      core.BuildRoutes(adapterName, "message", messageType),
		Adapter:     adapterName,
		BotID:       botID,
		Bot:         botPtr,
		Time:        eventTime(msg.Timestamp, now),
		Raw:         e,
		MessageType: messageType,
		UserID:      userID,
		GroupID:     groupID,
		MessageID:   messageID,
		RawMessage:  coreMsg.Raw,
		QuoteID:     quoteID,
		Sender: core.SenderInfo{
			UserID:   userID,
			Nickname: nickname,
			Card:     card,
			Role:     role,
		},
		Message: coreMsg,
		IsToMe:  isToMe,
		At:      at,
	}
}

func baseNotice(noticeType, subType string, bot *core.Bot) *core.Event {
	botID := ""
	var botPtr *core.Bot
	if bot != nil {
		botID = bot.ID
		botPtr = bot
	}
	return &core.Event{
		Kind:       core.KindNotice,
		Type:       "notice." + noticeType,
		Routes:     core.BuildRoutes(adapterName, "notice", noticeType, subType),
		Adapter:    adapterName,
		BotID:      botID,
		Bot:        botPtr,
		Time:       time.Now().Unix(),
		NoticeType: noticeType,
		SubType:    subType,
	}
}

func convertRecallEvent(e event.MessageRecallEvent) *core.Event {
	// BotID/Bot are filled by gooqConn.dispatchConverted.
	if e.Scene == message.MessageSceneGroup {
		ev := baseNotice("group.recall", "", nil)
		ev.GroupID = uinString(e.PeerUIN)
		ev.UserID = firstNonEmpty(uinString(e.SenderUIN), uinString(e.OperatorUIN))
		ev.OperatorID = uinString(e.OperatorUIN)
		ev.MessageID = strconv.FormatInt(e.MessageSeq, 10)
		ev.Raw = e
		return ev
	}
	ev := baseNotice("friend.recall", "", nil)
	ev.UserID = firstNonEmpty(uinString(e.SenderUIN), uinString(e.PeerUIN))
	ev.OperatorID = uinString(e.OperatorUIN)
	ev.MessageID = strconv.FormatInt(e.MessageSeq, 10)
	ev.Raw = e
	return ev
}

func convertGroupNudgeEvent(e event.GroupNudgeEvent) *core.Event {
	ev := baseNotice("group.poke", "", nil)
	ev.GroupID = uinString(e.GroupUIN)
	ev.UserID = uinString(e.SenderUIN)
	ev.OperatorID = uinString(e.SenderUIN)
	if target := uinString(e.ReceiverUIN); target != "" {
		ev.At = []string{target}
	}
	ev.Comment = e.DisplayAction
	ev.Raw = e
	return ev
}

func convertFriendNudgeEvent(e event.FriendNudgeEvent) *core.Event {
	if e.IsSelfSend && !e.IsSelfReceive {
		return nil
	}
	ev := baseNotice("friend.poke", "", nil)
	ev.UserID = uinString(e.UserUIN)
	ev.OperatorID = uinString(e.UserUIN)
	ev.IsToMe = e.IsSelfReceive
	ev.Comment = e.DisplayAction
	ev.Raw = e
	return ev
}

func convertGroupMemberIncreaseEvent(e event.GroupMemberIncreaseEvent) *core.Event {
	ev := baseNotice("group.increase", "", nil)
	ev.GroupID = uinString(e.GroupUIN)
	ev.UserID = uinString(e.UserUIN)
	if e.OperatorUIN != nil {
		ev.OperatorID = uinString(*e.OperatorUIN)
	} else if e.InvitorUIN != nil {
		ev.OperatorID = uinString(*e.InvitorUIN)
	}
	ev.Raw = e
	return ev
}

func convertGroupMemberDecreaseEvent(e event.GroupMemberDecreaseEvent) *core.Event {
	ev := baseNotice("group.decrease", "", nil)
	ev.GroupID = uinString(e.GroupUIN)
	ev.UserID = uinString(e.UserUIN)
	if e.OperatorUIN != nil {
		ev.OperatorID = uinString(*e.OperatorUIN)
	}
	ev.Raw = e
	return ev
}

func convertGroupAdminChangeEvent(e event.GroupAdminChangeEvent) *core.Event {
	sub := "unset"
	if e.IsSet {
		sub = "set"
	}
	ev := baseNotice("group.admin", sub, nil)
	ev.GroupID = uinString(e.GroupUIN)
	ev.UserID = uinString(e.UserUIN)
	ev.OperatorID = uinString(e.OperatorUIN)
	ev.Raw = e
	return ev
}

func convertGroupDisbandEvent(e event.GroupDisbandEvent) *core.Event {
	ev := baseNotice("group.disband", "", nil)
	ev.GroupID = uinString(e.GroupUIN)
	ev.OperatorID = uinString(e.OperatorUIN)
	ev.Raw = e
	return ev
}

func convertGroupNameChangeEvent(e event.GroupNameChangeEvent) *core.Event {
	ev := baseNotice("group.name", "", nil)
	ev.GroupID = uinString(e.GroupUIN)
	ev.OperatorID = uinString(e.OperatorUIN)
	ev.Comment = e.NewGroupName
	ev.Raw = e
	return ev
}

func convertGroupReactionEvent(e event.GroupMessageReactionEvent) *core.Event {
	ev := baseNotice("group.reaction", "", nil)
	ev.GroupID = uinString(e.GroupUIN)
	ev.UserID = uinString(e.UserUIN)
	ev.MessageID = strconv.FormatInt(e.MessageSeq, 10)
	ev.Comment = e.FaceID
	ev.Raw = e
	return ev
}

func convertFriendRequestEvent(e event.FriendRequestEvent) *core.Event {
	ev := &core.Event{
		Kind:        core.KindRequest,
		Type:        "request.friend",
		Routes:      core.BuildRoutes(adapterName, "request", "friend"),
		Adapter:     adapterName,
		Time:        time.Now().Unix(),
		RequestType: "friend",
		UserID:      uinString(e.InitiatorUIN),
		Comment:     e.Comment,
		Raw:         e,
	}
	return ev
}

func convertGroupJoinRequestEvent(e event.GroupJoinRequestEvent) *core.Event {
	ev := &core.Event{
		Kind:        core.KindRequest,
		Type:        "request.group.add",
		Routes:      core.BuildRoutes(adapterName, "request", "group", "add"),
		Adapter:     adapterName,
		Time:        time.Now().Unix(),
		RequestType: "group",
		SubType:     "add",
		UserID:      uinString(e.InitiatorUIN),
		GroupID:     uinString(e.GroupUIN),
		Comment:     e.Comment,
		Flag:        strconv.FormatInt(e.NotificationSeq, 10),
		Raw:         e,
	}
	return ev
}

// isSelfMessage reports whether a message event was sent by the given bot id.
func isSelfMessage(ev *core.Event, botID string) bool {
	if ev == nil || botID == "" {
		return false
	}
	return strings.TrimSpace(ev.UserID) == botID || strings.TrimSpace(ev.Sender.UserID) == botID
}
