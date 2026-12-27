package core

import (
	"errors"
	"fmt"
	"sync"
)

// ErrBotUnavailable 表示 Bot 缺少对应的适配器回调，无法完成该动作。
var ErrBotUnavailable = errors.New("wzai: bot does not provide the required callback")

// Bot is the bot account bound to an adapter. Adapters must implement the
// core methods (SendMessage, SendAPI); the convenience helpers below are
// built on SendAPI through capability-style calls.
type Bot struct {
	ID       string `json:"bot_id"`
	Adapter  string `json:"adapter"`
	Nickname string `json:"nickname,omitempty"`
	Online   bool   `json:"online"`

	// SendMessage delivers a message to a target. Adapter-provided.
	SendMessage func(target MessageTarget, message *Message) (*SentMessage, error)
	// SendAPI calls a raw adapter action. Adapter-provided.
	SendAPI func(action string, params map[string]any, out any) error
}

func (b *Bot) SendToUser(userID string, input any) (*SentMessage, error) {
	if b == nil || b.SendMessage == nil {
		return nil, ErrBotUnavailable
	}
	return b.SendMessage(MessageTarget{Type: "private", UserID: userID}, AsMessage(input))
}

func (b *Bot) SendToGroup(groupID string, input any) (*SentMessage, error) {
	if b == nil || b.SendMessage == nil {
		return nil, ErrBotUnavailable
	}
	return b.SendMessage(MessageTarget{Type: "group", GroupID: groupID}, AsMessage(input))
}

func (b *Bot) RecallMessage(messageID string) error {
	if b == nil || b.SendAPI == nil {
		return ErrBotUnavailable
	}
	return b.SendAPI("delete_msg", map[string]any{"message_id": messageID}, nil)
}

func (b *Bot) GetMessage(messageID string) (map[string]any, error) {
	if b == nil || b.SendAPI == nil {
		return nil, ErrBotUnavailable
	}
	var out map[string]any
	err := b.SendAPI("get_msg", map[string]any{"message_id": messageID}, &out)
	return out, err
}

// Capability is a versioned, targeted adapter capability.
type Capability struct {
	Name    string
	Version int
}

func DefineCapability(name string, version int) Capability {
	return Capability{Name: name, Version: version}
}

// CapabilityTarget selects which adapter/bot handles a capability call.
type CapabilityTarget struct {
	Adapter    string `json:"adapter"`
	BotID      string `json:"bot_id,omitempty"`
	ResourceID string `json:"resource_id,omitempty"`
}

type CapabilityHandler func(input any) (any, error)

type capabilityKey struct {
	name    string
	adapter string
	botID   string
}

// CapabilityRegistry holds registered capability handlers.
type CapabilityRegistry struct {
	mu       sync.RWMutex
	handlers map[capabilityKey]*capabilityEntry
	counter  uint64
}

// capabilityEntry 记录一次注册，注销时按 id 精确删除，
// 避免旧的注销函数误删后注册的新处理器。
type capabilityEntry struct {
	id uint64
	h  CapabilityHandler
}

func NewCapabilityRegistry() *CapabilityRegistry {
	return &CapabilityRegistry{handlers: make(map[capabilityKey]*capabilityEntry)}
}

func (r *CapabilityRegistry) Register(cap Capability, target CapabilityTarget, h CapabilityHandler) func() {
	if h == nil {
		return func() {}
	}
	k := capabilityKey{cap.Name, target.Adapter, target.BotID}
	r.mu.Lock()
	r.counter++
	ent := &capabilityEntry{id: r.counter, h: h}
	r.handlers[k] = ent
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		cur, ok := r.handlers[k]
		if ok && cur.id == ent.id {
			delete(r.handlers, k)
		}
	}
}

func (r *CapabilityRegistry) Invoke(target CapabilityTarget, cap Capability, input any) (any, error) {
	r.mu.RLock()
	ent, ok := r.handlers[capabilityKey{cap.Name, target.Adapter, target.BotID}]
	if !ok {
		ent, ok = r.handlers[capabilityKey{cap.Name, target.Adapter, ""}]
	}
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("capability %q not registered for adapter %q bot %q", cap.Name, target.Adapter, target.BotID)
	}
	return ent.h(input)
}

// Has reports whether a handler exists (exact or adapter-wide).
func (r *CapabilityRegistry) Has(target CapabilityTarget, capName string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.handlers[capabilityKey{capName, target.Adapter, target.BotID}]; ok {
		return true
	}
	_, ok := r.handlers[capabilityKey{capName, target.Adapter, ""}]
	return ok
}

// Clear removes all handlers (used at shutdown).
func (r *CapabilityRegistry) Clear() {
	r.mu.Lock()
	r.handlers = make(map[capabilityKey]*capabilityEntry)
	r.mu.Unlock()
}

var ErrAdapterNotFound = errors.New("wzai: adapter not found")
