package adapteronebot

import (
	"context"
	"fmt"
	"strconv"

	"github.com/wzai/wzai/core"
)

// Standard capabilities registered when a bot connects. Each maps to one or
// more OneBot v11 API calls.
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

func atoi(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// registerCapabilities wires all standard capability handlers for a forward
// connected bot.
func (c *conn) registerCapabilities(bot *core.Bot) {
	registerCapabilitiesFor(c.actx, bot, c.call)
}

// registerCapabilitiesFor wires capability handlers for a bot connected over
// either transport (forward or reverse).
func registerCapabilitiesFor(actx *core.AdapterContext, bot *core.Bot, call callFunc) {
	target := core.CapabilityTarget{Adapter: "onebotv11", BotID: bot.ID}
	invoke := func(action string, params map[string]any, out any) error {
		return call(context.Background(), action, params, out)
	}

	actx.RegisterCapability(capMessageSend, target, func(input any) (any, error) {
		req := asMap(input)
		m := asMessage(req["message"])
		if m == nil {
			return nil, fmt.Errorf("message.send: message is required")
		}
		return bot.SendMessage(targetOf(req["target"]), m)
	})

	actx.RegisterCapability(capMessageRecall, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("delete_msg", map[string]any{"message_id": atoi(toStr(req["message_id"]))}, nil)
	})

	actx.RegisterCapability(capMessageGet, target, func(input any) (any, error) {
		req := asMap(input)
		var out map[string]any
		err := invoke("get_msg", map[string]any{"message_id": atoi(toStr(req["message_id"]))}, &out)
		return out, err
	})

	actx.RegisterCapability(capMessageGetForward, target, func(input any) (any, error) {
		req := asMap(input)
		var out map[string]any
		err := invoke("get_forward_msg", map[string]any{"id": toStr(req["id"])}, &out)
		return out, err
	})

	actx.RegisterCapability(capForwardSend, target, func(input any) (any, error) {
		req := asMap(input)
		var out map[string]any
		err := invoke("send_forward_msg", req, &out)
		return out, err
	})

	actx.RegisterCapability(capMemberBan, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_group_ban", map[string]any{
			"group_id": atoi(toStr(req["group_id"])),
			"user_id":  atoi(toStr(req["user_id"])),
			"duration": toInt(req["duration"]),
		}, nil)
	})

	actx.RegisterCapability(capMemberKick, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_group_kick", map[string]any{
			"group_id":           atoi(toStr(req["group_id"])),
			"user_id":            atoi(toStr(req["user_id"])),
			"reject_add_request": toBool(req["reject_add_request"]),
		}, nil)
	})

	actx.RegisterCapability(capMemberSetCard, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_group_card", map[string]any{
			"group_id": atoi(toStr(req["group_id"])),
			"user_id":  atoi(toStr(req["user_id"])),
			"card":     toStr(req["card"]),
		}, nil)
	})

	actx.RegisterCapability(capMemberSetAdmin, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_group_admin", map[string]any{
			"group_id": atoi(toStr(req["group_id"])),
			"user_id":  atoi(toStr(req["user_id"])),
			"enable":   toBool(req["enable"]),
		}, nil)
	})

	actx.RegisterCapability(capMemberSetTitle, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_group_special_title", map[string]any{
			"group_id":      atoi(toStr(req["group_id"])),
			"user_id":       atoi(toStr(req["user_id"])),
			"special_title": toStr(req["title"]),
		}, nil)
	})

	actx.RegisterCapability(capMemberGetInfo, target, func(input any) (any, error) {
		req := asMap(input)
		var out map[string]any
		err := invoke("get_group_member_info", map[string]any{
			"group_id": atoi(toStr(req["group_id"])),
			"user_id":  atoi(toStr(req["user_id"])),
			"no_cache": toBool(req["no_cache"]),
		}, &out)
		return out, err
	})

	actx.RegisterCapability(capMemberPoke, target, func(input any) (any, error) {
		req := asMap(input)
		if gid := toStr(req["group_id"]); gid != "" {
			return nil, invoke("group_poke", map[string]any{
				"group_id": atoi(gid),
				"user_id":  atoi(toStr(req["user_id"])),
			}, nil)
		}
		return nil, invoke("friend_poke", map[string]any{
			"user_id": atoi(toStr(req["user_id"])),
		}, nil)
	})

	actx.RegisterCapability(capGroupGetInfo, target, func(input any) (any, error) {
		req := asMap(input)
		var out map[string]any
		err := invoke("get_group_info", map[string]any{
			"group_id": atoi(toStr(req["group_id"])),
			"no_cache": toBool(req["no_cache"]),
		}, &out)
		return out, err
	})

	actx.RegisterCapability(capGroupGetList, target, func(input any) (any, error) {
		var out []map[string]any
		err := invoke("get_group_list", map[string]any{}, &out)
		return out, err
	})

	actx.RegisterCapability(capGroupGetMembers, target, func(input any) (any, error) {
		req := asMap(input)
		var out []map[string]any
		err := invoke("get_group_member_list", map[string]any{
			"group_id": atoi(toStr(req["group_id"])),
		}, &out)
		return out, err
	})

	actx.RegisterCapability(capGroupLeave, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_group_leave", map[string]any{
			"group_id":   atoi(toStr(req["group_id"])),
			"is_dismiss": toBool(req["is_dismiss"]),
		}, nil)
	})

	actx.RegisterCapability(capGroupSetName, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_group_name", map[string]any{
			"group_id":   atoi(toStr(req["group_id"])),
			"group_name": toStr(req["group_name"]),
		}, nil)
	})

	actx.RegisterCapability(capGroupSetWholeBan, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_group_whole_ban", map[string]any{
			"group_id": atoi(toStr(req["group_id"])),
			"enable":   toBool(req["enable"]),
		}, nil)
	})

	actx.RegisterCapability(capGroupSetPortrait, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_group_portrait", map[string]any{
			"group_id": atoi(toStr(req["group_id"])),
			"file":     toStr(req["file"]),
		}, nil)
	})

	actx.RegisterCapability(capFriendGetInfo, target, func(input any) (any, error) {
		req := asMap(input)
		var out map[string]any
		err := invoke("get_stranger_info", map[string]any{
			"user_id": atoi(toStr(req["user_id"])),
		}, &out)
		return out, err
	})

	actx.RegisterCapability(capFriendGetList, target, func(input any) (any, error) {
		var out []map[string]any
		err := invoke("get_friend_list", map[string]any{}, &out)
		return out, err
	})

	actx.RegisterCapability(capFriendDelete, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("delete_friend", map[string]any{
			"user_id": atoi(toStr(req["user_id"])),
		}, nil)
	})

	actx.RegisterCapability(capProfileSet, target, func(input any) (any, error) {
		return nil, invoke("set_qq_profile", asMap(input), nil)
	})

	actx.RegisterCapability(capAvatarSet, target, func(input any) (any, error) {
		req := asMap(input)
		return nil, invoke("set_qq_avatar", map[string]any{"file": toStr(req["file"])}, nil)
	})

	actx.RegisterCapability(capAvatarGet, target, func(input any) (any, error) {
		req := asMap(input)
		var out map[string]any
		err := invoke("get_qq_avatar", map[string]any{"user_id": atoi(toStr(req["user_id"]))}, &out)
		return out, err
	})

	actx.RegisterCapability(capConversationGetHistory, target, func(input any) (any, error) {
		req := asMap(input)
		params := map[string]any{"count": toInt(req["count"])}
		if seq := toStr(req["message_seq"]); seq != "" {
			params["message_seq"] = atoi(seq)
		}
		var out map[string]any
		action := "get_friend_msg_history"
		if gid := toStr(req["group_id"]); gid != "" {
			params["group_id"] = atoi(gid)
			action = "get_group_msg_history"
		} else {
			params["user_id"] = atoi(toStr(req["user_id"]))
		}
		err := invoke(action, params, &out)
		return out, err
	})

	actx.RegisterCapability(capBotStatus, target, func(input any) (any, error) {
		var out map[string]any
		err := invoke("get_status", map[string]any{}, &out)
		return out, err
	})
}

// asMap normalizes an arbitrary capability input into a params map.
func asMap(input any) map[string]any {
	switch v := input.(type) {
	case nil:
		return map[string]any{}
	case map[string]any:
		return v
	default:
		return map[string]any{}
	}
}

func targetOf(v any) core.MessageTarget {
	m := asMap(v)
	return core.MessageTarget{
		Type:    toStr(m["type"]),
		UserID:  toStr(m["user_id"]),
		GroupID: toStr(m["group_id"]),
	}
}

func asMessage(v any) *core.Message {
	switch m := v.(type) {
	case nil:
		return nil
	case *core.Message:
		return m
	case core.Message:
		return &m
	case string:
		return core.AsMessage(m)
	default:
		return core.AsMessage(m)
	}
}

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
