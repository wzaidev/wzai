package core

import "sync"

// Event kinds
const (
	KindMessage = "message"
	KindNotice  = "notice"
	KindRequest = "request"
	KindMeta    = "meta_event"
	KindAdapter = "adapter"
)

// SenderInfo describes a message sender.
type SenderInfo struct {
	UserID   string `json:"user_id,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Card     string `json:"card,omitempty"`
	Role     string `json:"role,omitempty"` // owner | admin | member
}

// Event is the unified event envelope dispatched on the bus.
type Event struct {
	Kind   string   `json:"kind"`
	Type   string   `json:"type"` // e.g. message.group, notice.group.poke
	Routes []string `json:"routes"`

	Adapter string `json:"adapter"`
	BotID   string `json:"bot_id,omitempty"`
	Bot     *Bot   `json:"-"`

	Time int64 `json:"time,omitempty"`
	Raw  any   `json:"raw,omitempty"`

	// message fields
	MessageType string     `json:"message_type,omitempty"` // private | group
	SubType     string     `json:"sub_type,omitempty"`
	UserID      string     `json:"user_id,omitempty"`
	GroupID     string     `json:"group_id,omitempty"`
	GroupName   string     `json:"group_name,omitempty"`
	MessageID   string     `json:"message_id,omitempty"`
	RawMessage  string     `json:"raw_message,omitempty"`
	QuoteID     string     `json:"quote_id,omitempty"`
	Sender      SenderInfo `json:"sender"`
	Message     *Message   `json:"message,omitempty"`
	IsToMe      bool       `json:"is_to_me,omitempty"`
	At          []string   `json:"at,omitempty"`

	// notice / request fields
	NoticeType  string `json:"notice_type,omitempty"`
	RequestType string `json:"request_type,omitempty"`
	OperatorID  string `json:"operator_id,omitempty"`
	Flag        string `json:"flag,omitempty"`
	Comment     string `json:"comment,omitempty"`

	// meta
	MetaType string `json:"meta_event_type,omitempty"`

	// DedupBypass disables cross-adapter dedup for this event (route "!" prefix).
	DedupBypass bool `json:"-"`

	// Stopped marks that a handler requested event propagation to stop (for
	// example a low-priority external plugin returning handled/stop: true).
	// It is not serialized so the event wire format stays unchanged.
	Stopped bool `json:"-"`

	// reply helper bound by runtime
	replier func(*Event, *Message, bool) (*SentMessage, error)
}

var eventStopMu sync.Mutex

// Stop marks the event as handled and stops later priority/route groups from
// running. Handlers already running in the current group are not cancelled.
func (e *Event) Stop() {
	if e != nil {
		eventStopMu.Lock()
		e.Stopped = true
		eventStopMu.Unlock()
	}
}

// Reply sends a message back to the source of this event.
// 没有绑定机器人（或机器人缺少发送回调）时返回 ErrNoBot / ErrBotUnavailable，
// 不会 panic。
func (e *Event) Reply(input any, quote bool) (*SentMessage, error) {
	if e == nil {
		return nil, ErrNoBot
	}
	m := AsMessage(input)
	if m == nil {
		m = &Message{}
	}
	if e.replier != nil {
		return e.replier(e, m, quote)
	}
	if e.Bot == nil {
		return nil, ErrNoBot
	}
	// 事件没有经过 AdapterContext.Dispatch 时没有绑定 replier，
	// 这里退回使用事件自带的 Bot 发送。
	return replyViaBot(e.Bot, e, m, quote)
}

// Send sends a message to an explicit target using the event's bot.
func (e *Event) Send(target MessageTarget, input any) (*SentMessage, error) {
	if e == nil || e.Bot == nil {
		return nil, ErrNoBot
	}
	m := AsMessage(input)
	if m == nil {
		m = &Message{}
	}
	if e.Bot.SendMessage == nil {
		return nil, ErrBotUnavailable
	}
	return e.Bot.SendMessage(target, m)
}

// IsGroup reports whether the event came from a group.
func (e *Event) IsGroup() bool { return e != nil && e.MessageType == "group" }

// IsPrivate reports whether the event came from a private chat.
func (e *Event) IsPrivate() bool { return e != nil && e.MessageType == "private" }

// SenderName returns the best display name for the sender.
func (e *Event) SenderName() string {
	if e == nil {
		return ""
	}
	if e.Sender.Card != "" {
		return e.Sender.Card
	}
	if e.Sender.Nickname != "" {
		return e.Sender.Nickname
	}
	if e.UserID != "" {
		return e.UserID
	}
	return e.Sender.UserID
}

// Mentioned reports whether target is at-mentioned in the event.
func (e *Event) Mentioned(target string) bool {
	if e == nil || target == "" {
		return false
	}
	for _, at := range e.At {
		if at == target {
			return true
		}
	}
	return false
}

// SessionID returns a stable key identifying the conversation (group or
// private). Used for session state and wait-for-reply.
func (e *Event) SessionID() string {
	if e == nil {
		return ""
	}
	base := e.Adapter + ":" + e.BotID + ":"
	if e.GroupID != "" {
		return base + "group:" + e.GroupID
	}
	uid := e.UserID
	if uid == "" {
		uid = e.Sender.UserID
	}
	return base + "private:" + uid
}

// UserSessionID is SessionID scoped to the individual user (per-user state
// inside a group).
func (e *Event) UserSessionID() string {
	if e == nil {
		return ""
	}
	uid := e.UserID
	if uid == "" {
		uid = e.Sender.UserID
	}
	base := e.Adapter + ":" + e.BotID + ":" + uid
	if e.GroupID != "" {
		return base + "@group:" + e.GroupID
	}
	return base
}

// Recall recalls this message (if it's a message event).
func (e *Event) Recall() error {
	if e.Bot == nil || e.MessageID == "" {
		return ErrNoBot
	}
	return e.Bot.RecallMessage(e.MessageID)
}

// Approve approves a request event.
func (e *Event) Approve() error {
	if e.Bot == nil {
		return ErrNoBot
	}
	return e.Bot.SendAPI(approveAction(e), map[string]any{
		"flag": e.Flag, "sub_type": e.SubType, "approve": true,
	}, nil)
}

// Reject rejects a request event.
func (e *Event) Reject(reason string) error {
	if e.Bot == nil {
		return ErrNoBot
	}
	return e.Bot.SendAPI(approveAction(e), map[string]any{
		"flag": e.Flag, "sub_type": e.SubType, "approve": false, "reason": reason,
	}, nil)
}

func approveAction(e *Event) string {
	switch e.RequestType {
	case "friend":
		return "set_friend_add_request"
	case "group":
		return "set_group_add_request"
	}
	return e.RequestType
}

// BuildRoutes builds hierarchical routes for an event. Every intermediate
// depth is emitted, from the most specific route to the coarsest one within
// each namespace:
//
//	adapter="onebotv11", parts=["notice","group","poke"] ->
//	onebotv11:notice.group.poke, onebotv11:notice.group, onebotv11:notice,
//	onebotv11, notice.group.poke, notice.group, notice
func BuildRoutes(adapter string, parts ...string) []string {
	// Drop empty parts so optional subtypes don't produce "message.group.".
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			clean = append(clean, p)
		}
	}
	routes := make([]string, 0, 2*len(clean)+1)
	if adapter != "" {
		for i := len(clean); i > 0; i-- {
			routes = append(routes, adapter+":"+joinDot(clean[:i]))
		}
		routes = append(routes, adapter)
	}
	for i := len(clean); i > 0; i-- {
		routes = append(routes, joinDot(clean[:i]))
	}
	return routes
}

func joinDot(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "."
		}
		out += p
	}
	return out
}
