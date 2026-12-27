package adapteronebot

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/wzai/wzai/core"
)

// toOnebotMessage serializes a core.Message into an OneBot v11 segment array.
func toOnebotMessage(m *core.Message) []map[string]any {
	out := []map[string]any{}
	if m == nil {
		return out
	}
	for _, s := range m.Segments {
		data := map[string]any{}
		for k, v := range s.Data {
			data[k] = v
		}
		switch s.Type {
		case "at":
			if _, ok := data["qq"]; !ok {
				if q := s.Data["user_id"]; q != "" {
					data["qq"] = q
				}
			}
		case "reply":
			if _, ok := data["id"]; !ok {
				if q := s.Data["message_id"]; q != "" {
					data["id"] = q
				}
			}
		}
		if s.Attach != nil {
			a := s.Attach
			switch {
			case a.URL != "":
				data["file"] = a.URL
			case a.File != "":
				data["file"] = a.File
			case len(a.Data) > 0:
				data["file"] = "base64://" + base64.StdEncoding.EncodeToString(a.Data)
			}
			if a.Name != "" {
				data["name"] = a.Name
			}
		}
		out = append(out, map[string]any{"type": s.Type, "data": data})
	}
	return out
}

// onebotEvent is the inbound wire format (superset of OneBot v11).
type onebotEvent struct {
	PostType    string          `json:"post_type"`
	MessageType string          `json:"message_type"`
	SubType     string          `json:"sub_type"`
	NoticeType  string          `json:"notice_type"`
	RequestType string          `json:"request_type"`
	MetaType    string          `json:"meta_event_type"`
	Time        int64           `json:"time"`
	SelfID      int64           `json:"self_id"`
	UserID      int64           `json:"user_id"`
	GroupID     int64           `json:"group_id"`
	MessageID   int64           `json:"message_id"`
	MessageSeq  int64           `json:"message_seq"`
	RawMessage  string          `json:"raw_message"`
	Message     json.RawMessage `json:"message"`
	TargetID    int64           `json:"target_id"`
	OperatorID  int64           `json:"operator_id"`
	Sender      struct {
		UserID   int64  `json:"user_id"`
		Nickname string `json:"nickname"`
		Card     string `json:"card"`
		Role     string `json:"role"`
	} `json:"sender"`
	GroupName string          `json:"group_name"`
	Flag      string          `json:"flag"`
	Comment   string          `json:"comment"`
	Anonymous json.RawMessage `json:"anonymous"`
}

// dispatchEvent converts raw wire JSON into a core.Event and dispatches it.
func (c *conn) dispatchEvent(raw []byte) {
	c.mu.Lock()
	bot := c.bot
	c.mu.Unlock()
	ev := parseOnebotEvent(raw, bot)
	if ev == nil {
		return
	}
	c.actx.Dispatch(ev)
}

// parseOnebotEvent parses an event for a reverse-connected account.
func parseOnebotEvent(raw []byte, bot *core.Bot) *core.Event {
	selfID := ""
	if bot != nil {
		selfID = bot.ID
	}
	return parseOnebotEventWithSelf(raw, bot, selfID)
}

func parseOnebotEventWithSelf(raw []byte, bot *core.Bot, selfID string) *core.Event {
	var ob onebotEvent
	if err := json.Unmarshal(raw, &ob); err != nil {
		return nil
	}
	if selfID == "" && ob.SelfID != 0 {
		selfID = strconv.FormatInt(ob.SelfID, 10)
	}
	// Keep the decoded payload for plugins that need adapter-specific fields.
	rawMap := map[string]any{}
	_ = json.Unmarshal(raw, &rawMap)

	switch ob.PostType {
	case "message", "message_sent":
		ev := &core.Event{
			Kind:        core.KindMessage,
			MessageType: ob.MessageType,
			SubType:     ob.SubType,
			Adapter:     "onebotv11",
			BotID:       selfID,
			Bot:         bot,
			UserID:      strconv.FormatInt(ob.UserID, 10),
			GroupID:     strconv.FormatInt(ob.GroupID, 10),
			GroupName:   ob.GroupName,
			MessageID:   strconv.FormatInt(ob.MessageID, 10),
			RawMessage:  ob.RawMessage,
			Time:        ob.Time,
			Raw:         rawMap,
			Sender: core.SenderInfo{
				UserID:   strconv.FormatInt(ob.Sender.UserID, 10),
				Nickname: ob.Sender.Nickname,
				Card:     ob.Sender.Card,
				Role:     ob.Sender.Role,
			},
		}
		if ev.GroupID == "0" {
			ev.GroupID = ""
		}
		if ev.Sender.UserID == "0" {
			ev.Sender.UserID = ev.UserID
		}
		if ob.PostType == "message_sent" {
			ev.SubType = "self"
		}
		ev.Type = "message." + ob.MessageType
		if ob.SubType != "" {
			ev.Type += "." + ob.SubType
		}
		ev.Routes = core.BuildRoutes("onebotv11", "message", ob.MessageType, ob.SubType)

		if len(ob.Message) > 0 && string(ob.Message) != `""` && string(ob.Message) != "null" {
			if segs, text, ok := parseOnebotMessage(ob.Message); ok {
				ev.Message = &core.Message{Segments: segs, Raw: text}
				if ev.RawMessage == "" {
					ev.RawMessage = text
				}
				inspectSegments(ev, segs, selfID)
			}
		}
		if ev.Message == nil {
			ev.Message = core.AsMessage(ev.RawMessage)
		}
		// Self messages are our own sends mirrored back; never re-dispatch them
		// as user input (mioku drops these in AdapterContext.dispatch).
		if ev.UserID == selfID && ob.PostType == "message" {
			return nil
		}
		return ev

	case "notice":
		ev := &core.Event{
			Kind:       core.KindNotice,
			NoticeType: ob.NoticeType,
			SubType:    ob.SubType,
			Adapter:    "onebotv11",
			BotID:      selfID,
			Bot:        bot,
			UserID:     strconv.FormatInt(ob.UserID, 10),
			GroupID:    strconv.FormatInt(ob.GroupID, 10),
			OperatorID: strconv.FormatInt(ob.OperatorID, 10),
			Sender: core.SenderInfo{
				UserID:   strconv.FormatInt(ob.Sender.UserID, 10),
				Nickname: ob.Sender.Nickname,
				Card:     ob.Sender.Card,
				Role:     ob.Sender.Role,
			},
			Time: ob.Time,
			Raw:  rawMap,
		}
		if ev.GroupID == "0" {
			ev.GroupID = ""
		}
		// Expose the poke target as MessageID-free "at" so plugins can tell
		// whether they were poked without decoding Raw.
		if ob.NoticeType == "notify" && ob.SubType == "poke" && ob.TargetID != 0 {
			ev.At = []string{strconv.FormatInt(ob.TargetID, 10)}
			if strconv.FormatInt(ob.TargetID, 10) == selfID {
				ev.IsToMe = true
			}
		}
		ev.Type = "notice"
		if ob.NoticeType != "" {
			ev.Type += "." + ob.NoticeType
		}
		if ob.SubType != "" {
			ev.Type += "." + ob.SubType
		}
		ev.Routes = core.BuildRoutes("onebotv11", "notice", ob.NoticeType, ob.SubType)
		return ev

	case "request":
		ev := &core.Event{
			Kind:        core.KindRequest,
			RequestType: ob.RequestType,
			SubType:     ob.SubType,
			Adapter:     "onebotv11",
			BotID:       selfID,
			Bot:         bot,
			UserID:      strconv.FormatInt(ob.UserID, 10),
			GroupID:     strconv.FormatInt(ob.GroupID, 10),
			Flag:        ob.Flag,
			Comment:     ob.Comment,
			Time:        ob.Time,
			Raw:         rawMap,
		}
		if ev.GroupID == "0" {
			ev.GroupID = ""
		}
		ev.Type = "request"
		if ob.RequestType != "" {
			ev.Type += "." + ob.RequestType
		}
		if ob.SubType != "" {
			ev.Type += "." + ob.SubType
		}
		ev.Routes = core.BuildRoutes("onebotv11", "request", ob.RequestType, ob.SubType)
		return ev

	case "meta_event":
		if ob.MetaType == "lifecycle" {
			// heartbeat/lifecycle are noise for plugins; the adapter already
			// tracks connection state.
			return nil
		}
		ev := &core.Event{
			Kind:     core.KindMeta,
			MetaType: ob.MetaType,
			SubType:  ob.SubType,
			Adapter:  "onebotv11",
			BotID:    selfID,
			Bot:      bot,
			Time:     ob.Time,
			Raw:      rawMap,
		}
		ev.Type = "meta_event." + ob.MetaType
		ev.Routes = core.BuildRoutes("onebotv11", "meta_event", ob.MetaType)
		return ev
	}
	return nil
}

// inspectSegments fills At / QuoteID / IsToMe from parsed segments.
func inspectSegments(ev *core.Event, segs []core.Segment, selfID string) {
	for _, s := range segs {
		switch s.Type {
		case "at":
			qq := s.Data["qq"]
			if qq == "" {
				qq = s.Data["user_id"]
			}
			if qq == "" {
				continue
			}
			ev.At = append(ev.At, qq)
			if qq == selfID {
				ev.IsToMe = true
			}
		case "reply":
			id := s.Data["id"]
			if id == "" {
				id = s.Data["message_id"]
			}
			if id != "" {
				ev.QuoteID = id
			}
		}
	}
}

// parseOnebotMessage parses the OneBot message field (array or CQ string).
func parseOnebotMessage(raw json.RawMessage) ([]core.Segment, string, bool) {
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return nil, "", false
	}
	if raw[0] == '[' {
		var arr []struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil, "", false
		}
		segs := make([]core.Segment, 0, len(arr))
		var text strings.Builder
		for _, s := range arr {
			data := map[string]string{}
			for k, v := range s.Data {
				switch x := v.(type) {
				case string:
					data[k] = x
				case float64:
					data[k] = strconv.FormatInt(int64(x), 10)
				case bool:
					if x {
						data[k] = "true"
					} else {
						data[k] = "false"
					}
				case nil:
				default:
					if b, err := json.Marshal(x); err == nil {
						data[k] = string(b)
					}
				}
			}
			segs = append(segs, core.Segment{Type: s.Type, Data: data})
			if s.Type == "text" {
				text.WriteString(data["text"])
			}
		}
		return segs, text.String(), true
	}
	// CQ string form
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return nil, "", false
	}
	return parseCQString(s)
}

// cqRe matches [CQ:type,key=value,...] escapes.
var cqUnescape = strings.NewReplacer("&#91;", "[", "&#93;", "]", "&#44;", ",", "&amp;", "&")

// parseCQString parses the legacy CQ-coded string format.
func parseCQString(s string) ([]core.Segment, string, bool) {
	var segs []core.Segment
	var text strings.Builder
	rest := s
	for {
		idx := strings.Index(rest, "[CQ:")
		if idx < 0 {
			if rest != "" {
				text.WriteString(cqUnescape.Replace(rest))
				segs = append(segs, core.S.Text(cqUnescape.Replace(rest)))
			}
			break
		}
		if idx > 0 {
			head := cqUnescape.Replace(rest[:idx])
			text.WriteString(head)
			segs = append(segs, core.S.Text(head))
		}
		end := strings.Index(rest[idx:], "]")
		if end < 0 {
			break
		}
		body := rest[idx+len("[CQ:") : idx+end]
		rest = rest[idx+end+1:]
		parts := strings.Split(body, ",")
		if len(parts) == 0 {
			continue
		}
		segType := parts[0]
		data := map[string]string{}
		for _, kv := range parts[1:] {
			if i := strings.Index(kv, "="); i > 0 {
				data[kv[:i]] = cqUnescape.Replace(kv[i+1:])
			}
		}
		segs = append(segs, core.Segment{Type: segType, Data: data})
	}
	return segs, text.String(), true
}
