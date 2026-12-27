// 本文件对应 Python 版 src/desktop_pet/hooks.py：
// 桌宠对插件公开的观察型事件（ready/closed/clicked/drag/visibility/skin）。
//
// Go 版用进程内订阅通道实现；事件同时写入状态快照，便于 Web 页面显示。

package desktoppet

import (
	"context"
	"sync"
	"time"
)

// Event 是一条桌宠事件。
type Event struct {
	Name    string         `json:"name"`
	Payload map[string]any `json:"payload,omitempty"`
	Time    time.Time      `json:"time"`
}

// HookBus 是桌宠事件的发布/订阅中心。
type HookBus struct {
	mu     sync.RWMutex
	subs   map[int]chan Event
	nextID int
	status map[string]any
	last   *Event
}

// NewHookBus 创建事件总线。
func NewHookBus() *HookBus {
	return &HookBus{subs: make(map[int]chan Event), status: map[string]any{}}
}

// Subscribe 订阅事件；返回的取消函数可重复调用。
func (b *HookBus) Subscribe(buffer int) (<-chan Event, func()) {
	if buffer <= 0 {
		buffer = 16
	}
	b.mu.Lock()
	id := b.nextID
	b.nextID++
	ch := make(chan Event, buffer)
	b.subs[id] = ch
	b.mu.Unlock()

	cancel := func() {
		b.mu.Lock()
		if existing, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(existing)
		}
		b.mu.Unlock()
	}
	return ch, cancel
}

// Emit 发布事件；订阅者缓冲满时丢弃该订阅者，不阻塞调用方。
func (b *HookBus) Emit(ctx context.Context, name string, payload map[string]any) {
	event := Event{Name: name, Payload: payload, Time: time.Now()}
	b.mu.Lock()
	b.last = &event
	b.status["last_event"] = name
	b.status["last_event_at"] = event.Time.Format(time.RFC3339Nano)
	for key, value := range payload {
		b.status[key] = value
	}
	subs := make([]chan Event, 0, len(b.subs))
	for _, ch := range b.subs {
		subs = append(subs, ch)
	}
	b.mu.Unlock()

	select {
	case <-ctx.Done():
		return
	default:
	}
	for _, ch := range subs {
		select {
		case ch <- event:
		default:
		}
	}
}

// Status 返回最近事件组成的状态快照。
func (b *HookBus) Status() map[string]any {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make(map[string]any, len(b.status))
	for key, value := range b.status {
		out[key] = value
	}
	return out
}

// LastEvent 返回最近一条事件。
func (b *HookBus) LastEvent() *Event {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.last == nil {
		return nil
	}
	copied := *b.last
	return &copied
}

// HookSpec 描述一个桌宠事件，对应 Python 版 HookSpec。
type HookSpec struct {
	Name                string         `json:"name"`
	Description         string         `json:"description"`
	Parameters          map[string]any `json:"parameters_schema"`
	DefaultTimeout      int            `json:"default_timeout_ms"`
	AllowBlocking       bool           `json:"allow_blocking"`
	AllowObserve        bool           `json:"allow_observe"`
	AllowAbort          bool           `json:"allow_abort"`
	AllowKwargsMutation bool           `json:"allow_kwargs_mutation"`
}

// DesktopPetHookSpecs 返回与 Python 版一致的桌宠 hook 声明。
func DesktopPetHookSpecs() []HookSpec {
	events := []struct {
		name        string
		description string
		properties  map[string]any
	}{
		{"ready", "桌宠窗口已就绪", map[string]any{}},
		{"closed", "桌宠窗口已退出", map[string]any{"reason": map[string]any{"type": "string"}}},
		{"clicked", "用户点击桌宠", map[string]any{}},
		{"drag_started", "用户开始实际拖动桌宠", map[string]any{
			"gesture_id": map[string]any{"type": "string"},
			"offset_x":   map[string]any{"type": "integer"},
			"offset_y":   map[string]any{"type": "integer"},
			"scale":      map[string]any{"type": "number"},
		}},
		{"drag_ended", "用户结束或取消拖动桌宠", map[string]any{"gesture_id": map[string]any{"type": "string"}}},
		{"visibility_changed", "桌宠可见状态改变", map[string]any{"visible": map[string]any{"type": "boolean"}}},
		{"skin_changed", "桌宠皮肤已切换", map[string]any{"skin_id": map[string]any{"type": "string"}}},
	}
	specs := make([]HookSpec, 0, len(events))
	for _, item := range events {
		required := make([]string, 0, len(item.properties))
		for key := range item.properties {
			required = append(required, key)
		}
		specs = append(specs, HookSpec{
			Name:           "desktop_pet." + item.name,
			Description:    item.description,
			Parameters:     map[string]any{"type": "object", "properties": item.properties, "required": required},
			DefaultTimeout: 5000,
			AllowObserve:   true,
		})
	}
	return specs
}
