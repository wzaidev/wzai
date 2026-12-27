//go:build icqq

package adaptericqq

import (
	"fmt"
	"strconv"
	"time"

	"github.com/wzai/wzai/core"
	lcgq "lcgq"
	lcgqevent "lcgq/event"
)

// dispatchPrivateMessage builds and dispatches a private message event.
func (b *botConn) dispatchPrivateMessage(cli *lcgq.Client, e *lcgqevent.PrivateMessageEvent) {
	bot := b.currentBot()
	if bot == nil {
		return
	}
	userID := fmt.Sprintf("%d", e.UserId)
	nickname := ""
	if e.Sender != nil {
		nickname = e.Sender.Nickname
	}
	msg := fromTextMessage(e.Message)
	ev := &core.Event{
		Kind:        core.KindMessage,
		Type:        "message.private",
		Routes:      core.BuildRoutes(adapterName, "message", "private"),
		Adapter:     adapterName,
		BotID:       bot.ID,
		Bot:         bot,
		Time:        time.Now().UnixMilli(),
		Raw:         e,
		MessageType: "private",
		UserID:      userID,
		MessageID:   e.MessageId,
		RawMessage:  e.Message,
		Sender: core.SenderInfo{
			UserID:   userID,
			Nickname: nickname,
		},
		Message: msg,
	}
	b.actx.Dispatch(ev)
}

// dispatchGroupMessage builds and dispatches a group message event.
func (b *botConn) dispatchGroupMessage(cli *lcgq.Client, e *lcgqevent.GroupMessageEvent) {
	bot := b.currentBot()
	if bot == nil {
		return
	}
	userID := fmt.Sprintf("%d", e.UserId)
	nickname := ""
	card := ""
	if e.Sender != nil {
		nickname = e.Sender.Nickname
		card = e.Sender.CardName
	}
	groupID := fmt.Sprintf("%d", e.GroupId)
	msg := fromTextMessage(e.Message)
	role := ""
	if e.Sender != nil {
		switch e.Sender.Role {
		case 3:
			role = "owner"
		case 2:
			role = "admin"
		case 1:
			role = "member"
		}
	}
	ev := &core.Event{
		Kind:        core.KindMessage,
		Type:        "message.group",
		Routes:      core.BuildRoutes(adapterName, "message", "group"),
		Adapter:     adapterName,
		BotID:       bot.ID,
		Bot:         bot,
		Time:        time.Now().UnixMilli(),
		Raw:         e,
		MessageType: "group",
		UserID:      userID,
		GroupID:     groupID,
		MessageID:   e.MessageId,
		RawMessage:  e.Message,
		Sender: core.SenderInfo{
			UserID:   userID,
			Nickname: nickname,
			Card:     card,
			Role:     role,
		},
		Message: msg,
	}
	if bot.ID != "" && ev.UserID == bot.ID {
		return // ignore our own mirrored message
	}
	if bot.ID != "" && ev.UserID == bot.ID {
		return // ignore our own mirrored message
	}
	b.actx.Dispatch(ev)
}

// dispatchNotice dispatches a notice event derived from a lcgq event.
func (b *botConn) dispatchNotice(noticeType, subType, userID, groupID, operatorID string, raw any) {
	bot := b.currentBot()
	if bot == nil {
		return
	}
	ev := &core.Event{
		Kind:       core.KindNotice,
		Type:       "notice." + noticeType,
		Routes:     core.BuildRoutes(adapterName, "notice", noticeType, subType),
		Adapter:    adapterName,
		BotID:      bot.ID,
		Bot:        bot,
		Time:       time.Now().UnixMilli(),
		Raw:        raw,
		NoticeType: noticeType,
		SubType:    subType,
		UserID:     userID,
		GroupID:    groupID,
		OperatorID: operatorID,
	}
	b.actx.Dispatch(ev)
}

// dispatchRequest dispatches a request event (friend add / group invite / join).
func (b *botConn) dispatchRequest(reqType, subType, userID, groupID, flag, comment string, raw any) {
	bot := b.currentBot()
	if bot == nil {
		return
	}
	ev := &core.Event{
		Kind:        core.KindRequest,
		Type:        "request." + reqType,
		Routes:      core.BuildRoutes(adapterName, "request", reqType, subType),
		Adapter:     adapterName,
		BotID:       bot.ID,
		Bot:         bot,
		Time:        time.Now().UnixMilli(),
		Raw:         raw,
		RequestType: reqType,
		SubType:     subType,
		UserID:      userID,
		GroupID:     groupID,
		Flag:        flag,
		Comment:     comment,
	}
	b.actx.Dispatch(ev)
}

func (b *botConn) currentBot() *core.Bot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bot
}

// Message ID helpers: lcgq sends return (seq, rand); ids are "<seq>:<rand>".
func makeMsgID(seq, rand int32) string {
	return fmt.Sprintf("%d:%d", seq, rand)
}

// parseMsgID decodes an id produced by makeMsgID.
func parseMsgID(id string) (seq, rand int32, ok bool) {
	parts := splitID(id, 2)
	if parts == nil {
		return 0, 0, false
	}
	a, err1 := strconv.ParseInt(parts[0], 10, 32)
	c, err2 := strconv.ParseInt(parts[1], 10, 32)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return int32(a), int32(c), true
}

func splitID(id string, want int) []string {
	var parts []string
	cur := ""
	for _, r := range id {
		if r == ':' {
			parts = append(parts, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	parts = append(parts, cur)
	if len(parts) != want {
		return nil
	}
	return parts
}
