//go:build icqq

package adaptericqq

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/wzai/wzai/core"
	lcgq "lcgq"
	lcgqservice "lcgq/service"
)

// Standard capabilities (same names as the onebot adapter).
var (
	capMessageSend            = core.DefineCapability("message.send", 1)
	capMessageRecall          = core.DefineCapability("message.recall", 1)
	capMessageGet             = core.DefineCapability("message.get", 1)
	capMessageGetForward      = core.DefineCapability("message.getForward", 1)
	capForwardSend            = core.DefineCapability("forward.send", 1)
	capMemberBan              = core.DefineCapability("member.ban", 1)
	capMemberKick             = core.DefineCapability("member.kick", 1)
	capMemberSetCard          = core.DefineCapability("member.setCard", 1)
	capMemberSetAdmin         = core.DefineCapability("member.setAdmin", 1)
	capMemberSetTitle         = core.DefineCapability("member.setTitle", 1)
	capMemberGetInfo          = core.DefineCapability("member.getInfo", 1)
	capMemberPoke             = core.DefineCapability("member.poke", 1)
	capGroupGetInfo           = core.DefineCapability("group.getInfo", 1)
	capGroupGetList           = core.DefineCapability("group.getList", 1)
	capGroupGetMembers        = core.DefineCapability("group.getMembers", 1)
	capGroupLeave             = core.DefineCapability("group.leave", 1)
	capGroupSetName           = core.DefineCapability("group.setName", 1)
	capGroupSetWholeBan       = core.DefineCapability("group.setWholeBan", 1)
	capGroupSetPortrait       = core.DefineCapability("group.setPortrait", 1)
	capFriendGetInfo          = core.DefineCapability("friend.getInfo", 1)
	capFriendGetList          = core.DefineCapability("friend.getList", 1)
	capFriendDelete           = core.DefineCapability("friend.delete", 1)
	capProfileSet             = core.DefineCapability("profile.set", 1)
	capAvatarSet              = core.DefineCapability("avatar.set", 1)
	capAvatarGet              = core.DefineCapability("avatar.get", 1)
	capConversationGetHistory = core.DefineCapability("conversation.getHistory", 1)
	capBotStatus              = core.DefineCapability("bot.status", 1)
)

const errNotSupported = "icqq: %s not supported by lcgq"

func notSupported(name string) error {
	return fmt.Errorf(errNotSupported, name)
}

// registerCapabilities wires all standard capability handlers for a connected bot.
func (b *botConn) registerCapabilities(bot *core.Bot, cli *lcgq.Client) {
	target := core.CapabilityTarget{Adapter: "icqq", BotID: bot.ID}

	b.actx.RegisterCapability(capMessageSend, target, func(input any) (any, error) {
		req := input.(map[string]any)
		t := req["target"].(map[string]any)
		m := req["message"].(*core.Message)
		return bot.SendMessage(core.MessageTarget{
			Type:    toStr(t["type"]),
			UserID:  toStr(t["user_id"]),
			GroupID: toStr(t["group_id"]),
		}, m)
	})

	b.actx.RegisterCapability(capMessageRecall, target, func(input any) (any, error) {
		req := input.(map[string]any)
		return nil, b.recallMessage(cli, toStr(req["message_id"]), toInt64(req["group_id"]), toInt64(req["user_id"]))
	})

	b.actx.RegisterCapability(capMessageGet, target, func(input any) (any, error) {
		return nil, notSupported("message.get")
	})

	b.actx.RegisterCapability(capMessageGetForward, target, func(input any) (any, error) {
		return nil, notSupported("message.getForward")
	})

	b.actx.RegisterCapability(capForwardSend, target, func(input any) (any, error) {
		return nil, notSupported("forward.send")
	})

	b.actx.RegisterCapability(capMemberBan, target, func(input any) (any, error) {
		return nil, notSupported("member.ban")
	})

	b.actx.RegisterCapability(capMemberKick, target, func(input any) (any, error) {
		return nil, notSupported("member.kick")
	})

	b.actx.RegisterCapability(capMemberSetCard, target, func(input any) (any, error) {
		return nil, notSupported("member.setCard")
	})

	b.actx.RegisterCapability(capMemberSetAdmin, target, func(input any) (any, error) {
		return nil, notSupported("member.setAdmin")
	})

	b.actx.RegisterCapability(capMemberSetTitle, target, func(input any) (any, error) {
		return nil, notSupported("member.setTitle")
	})

	b.actx.RegisterCapability(capMemberGetInfo, target, func(input any) (any, error) {
		return nil, notSupported("member.getInfo")
	})

	b.actx.RegisterCapability(capMemberPoke, target, func(input any) (any, error) {
		return nil, notSupported("member.poke")
	})

	b.actx.RegisterCapability(capGroupGetInfo, target, func(input any) (any, error) {
		return nil, notSupported("group.getInfo")
	})

	b.actx.RegisterCapability(capGroupGetList, target, func(input any) (any, error) {
		return nil, notSupported("group.getList")
	})

	b.actx.RegisterCapability(capGroupGetMembers, target, func(input any) (any, error) {
		return nil, notSupported("group.getMembers")
	})

	b.actx.RegisterCapability(capGroupLeave, target, func(input any) (any, error) {
		return nil, notSupported("group.leave")
	})

	b.actx.RegisterCapability(capGroupSetName, target, func(input any) (any, error) {
		return nil, notSupported("group.setName")
	})

	b.actx.RegisterCapability(capGroupSetWholeBan, target, func(input any) (any, error) {
		return nil, notSupported("group.setWholeBan")
	})

	b.actx.RegisterCapability(capGroupSetPortrait, target, func(input any) (any, error) {
		return nil, notSupported("group.setPortrait")
	})

	b.actx.RegisterCapability(capFriendGetInfo, target, func(input any) (any, error) {
		return nil, notSupported("friend.getInfo")
	})

	b.actx.RegisterCapability(capFriendGetList, target, func(input any) (any, error) {
		return nil, notSupported("friend.getList")
	})

	b.actx.RegisterCapability(capFriendDelete, target, func(input any) (any, error) {
		return nil, notSupported("friend.delete")
	})

	b.actx.RegisterCapability(capProfileSet, target, func(input any) (any, error) {
		return nil, notSupported("profile.set")
	})

	b.actx.RegisterCapability(capAvatarSet, target, func(input any) (any, error) {
		return nil, notSupported("avatar.set")
	})

	b.actx.RegisterCapability(capAvatarGet, target, func(input any) (any, error) {
		return nil, notSupported("avatar.get")
	})

	b.actx.RegisterCapability(capConversationGetHistory, target, func(input any) (any, error) {
		return nil, notSupported("conversation.getHistory")
	})

	b.actx.RegisterCapability(capBotStatus, target, func(input any) (any, error) {
		return map[string]any{
			"online":   cli.IsOnline(),
			"uin":      cli.GetUin(),
			"protocol": lcgq.GetProtocolNames()[cli.GetProtocol()],
		}, nil
	})
}

// sendAPI maps raw API actions to lcgq client operations.
func (b *botConn) sendAPI(cli *lcgq.Client, action string, params map[string]any, out any) error {
	switch action {
	case "delete_msg":
		return b.recallMessage(cli, toStr(params["message_id"]), toInt64(params["group_id"]), toInt64(params["user_id"]))
	case "get_login_info":
		if m, ok := out.(*map[string]any); ok {
			*m = map[string]any{"user_id": cli.GetUin(), "nickname": ""}
		}
		return nil
	case "get_status":
		if m, ok := out.(*map[string]any); ok {
			*m = map[string]any{"online": cli.IsOnline(), "uin": cli.GetUin()}
		}
		return nil
	default:
		return notSupported("api " + action)
	}
}

// recallMessage recalls a message by its encoded "<seq>:<rand>" ID. Exactly
// one of groupID (group recall) or userID (private recall) must be non-zero.
func (b *botConn) recallMessage(cli *lcgq.Client, id string, groupID, userID int64) error {
	seq, rand, ok := parseMsgID(id)
	if !ok {
		return fmt.Errorf("icqq: invalid message id %q", id)
	}
	svc := lcgqservice.NewSendMessageService(cli.GetBotContext())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if groupID != 0 {
		return svc.RecallGroupMessage(ctx, groupID, seq, rand)
	}
	if userID != 0 {
		return svc.RecallPrivateMessage(ctx, userID, seq, rand, time.Now().Unix())
	}
	return fmt.Errorf("icqq: recall requires group_id or user_id")
}

// ---- helpers ----

func toStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return ""
	}
}

func toInt(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	default:
		return 0
	}
}

func toInt64(v any) int64 { return toInt(v) }

func toBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "true" || x == "1"
	case float64:
		return x != 0
	default:
		return false
	}
}
