package adaptergooq

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/wzai/wzai/core"
)

// Standard capabilities use the same names as the onebotv11 adapter.
// Only message.send, message.recall and bot.status are backed by gooq here;
// the rest return an explicit not-supported error instead of silently failing.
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

func notSupported(name string) error {
	return fmt.Errorf("gooq: %s not supported", name)
}

func (c *gooqConn) registerCapabilities(bot *core.Bot, cli pcClient) []func() {
	if c.actx == nil || bot == nil {
		return nil
	}
	target := core.CapabilityTarget{Adapter: adapterName, BotID: bot.ID}
	unsubs := make([]func(), 0, 4)
	reg := func(cap core.Capability, h core.CapabilityHandler) {
		unsubs = append(unsubs, c.actx.RegisterCapability(cap, target, h))
	}
	unsupported := func(name string) core.CapabilityHandler {
		return func(any) (any, error) { return nil, notSupported(name) }
	}

	reg(capMessageSend, func(input any) (any, error) {
		req := asMap(input)
		m := asMessage(req["message"])
		if m == nil {
			return nil, fmt.Errorf("message.send: message is required")
		}
		return bot.SendMessage(targetOf(req["target"]), m)
	})
	reg(capMessageRecall, func(input any) (any, error) {
		req := asMap(input)
		msgID := toStr(req["message_id"])
		groupID := toStr(req["group_id"])
		userID := toStr(req["user_id"])
		if groupID == "" && userID == "" {
			if t, ok := c.lookupTarget(msgID); ok {
				groupID, userID = t.GroupID, t.UserID
			}
		}
		return nil, recallMessage(context.Background(), cli, msgID, groupID, userID)
	})
	reg(capBotStatus, func(any) (any, error) {
		return c.statusMap(cli), nil
	})
	reg(capMessageGet, unsupported("message.get"))
	reg(capMessageGetForward, unsupported("message.getForward"))
	reg(capForwardSend, unsupported("forward.send"))
	reg(capMemberBan, unsupported("member.ban"))
	reg(capMemberKick, unsupported("member.kick"))
	reg(capMemberSetCard, unsupported("member.setCard"))
	reg(capMemberSetAdmin, unsupported("member.setAdmin"))
	reg(capMemberSetTitle, unsupported("member.setTitle"))
	reg(capMemberGetInfo, unsupported("member.getInfo"))
	reg(capMemberPoke, unsupported("member.poke"))
	reg(capGroupGetInfo, unsupported("group.getInfo"))
	reg(capGroupGetList, unsupported("group.getList"))
	reg(capGroupGetMembers, unsupported("group.getMembers"))
	reg(capGroupLeave, unsupported("group.leave"))
	reg(capGroupSetName, unsupported("group.setName"))
	reg(capGroupSetWholeBan, unsupported("group.setWholeBan"))
	reg(capGroupSetPortrait, unsupported("group.setPortrait"))
	reg(capFriendGetInfo, unsupported("friend.getInfo"))
	reg(capFriendGetList, unsupported("friend.getList"))
	reg(capFriendDelete, unsupported("friend.delete"))
	reg(capProfileSet, unsupported("profile.set"))
	reg(capAvatarSet, unsupported("avatar.set"))
	reg(capAvatarGet, unsupported("avatar.get"))
	reg(capConversationGetHistory, unsupported("conversation.getHistory"))
	return unsubs
}

func (c *gooqConn) statusMap(cli pcClient) map[string]any {
	uin := c.cfg.Uin
	online := false
	if cli != nil {
		if u, err := cli.UIN(); err == nil && u != 0 {
			uin = u
		}
		online = cli.IsLoggedIn()
	}
	c.mu.Lock()
	if c.online {
		online = true
	}
	qrURL := c.qrURL
	c.mu.Unlock()
	status := map[string]any{
		"online":      online,
		"connected":   online,
		"uin":         uin,
		"protocol":    "gooq",
		"app":         c.cfg.App,
		"sign_format": c.cfg.SignFormat,
		"sign_url":    c.cfg.SignURL,
		"instance":    c.cfg.Name,
	}
	if qrURL != "" {
		status["qr_url"] = qrURL
	}
	return status
}

// sendAPI implements the small raw API surface used by core helpers.
func (c *gooqConn) sendAPI(cli pcClient, action string, params map[string]any, out any) error {
	switch strings.TrimSpace(action) {
	case "delete_msg":
		msgID := toStr(params["message_id"])
		groupID := toStr(params["group_id"])
		userID := toStr(params["user_id"])
		if groupID == "" && userID == "" {
			if t, ok := c.lookupTarget(msgID); ok {
				groupID, userID = t.GroupID, t.UserID
			}
		}
		return recallMessage(context.Background(), cli, msgID, groupID, userID)
	case "get_login_info":
		uin := c.cfg.Uin
		if cli != nil {
			if u, err := cli.UIN(); err == nil && u != 0 {
				uin = u
			}
		}
		return writeOut(out, map[string]any{"user_id": uin, "uin": uin, "nickname": ""})
	case "get_status", "bot.status":
		return writeOut(out, c.statusMap(cli))
	default:
		return notSupported("api " + action)
	}
}

// ---- recent message target cache (for recall without explicit peer id) ----

func (c *gooqConn) rememberTarget(messageID string, target core.MessageTarget) {
	if strings.TrimSpace(messageID) == "" {
		return
	}
	c.mu.Lock()
	if c.targets == nil {
		c.targets = make(map[string]core.MessageTarget)
	}
	if len(c.targets) >= 1024 {
		c.targets = make(map[string]core.MessageTarget)
	}
	c.targets[messageID] = target
	c.mu.Unlock()
}

func (c *gooqConn) lookupTarget(messageID string) (core.MessageTarget, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.targets[strings.TrimSpace(messageID)]
	return t, ok
}

// ---- input normalization helpers ----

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

func targetOf(v any) core.MessageTarget {
	switch t := v.(type) {
	case core.MessageTarget:
		return t
	case *core.MessageTarget:
		if t != nil {
			return *t
		}
		return core.MessageTarget{}
	}
	m := asMap(v)
	return core.MessageTarget{
		Type:    toStr(m["type"]),
		UserID:  toStr(m["user_id"]),
		GroupID: toStr(m["group_id"]),
	}
}

func toStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case json.Number:
		return x.String()
	default:
		return ""
	}
}

func writeOut(out any, value any) error {
	if out == nil {
		return nil
	}
	if m, ok := out.(*map[string]any); ok {
		if src, ok := value.(map[string]any); ok {
			*m = src
			return nil
		}
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, out)
}
