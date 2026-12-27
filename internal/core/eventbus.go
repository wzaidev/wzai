package core

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
)

// EventType 是事件类型枚举。
type EventType string

// 事件类型常量，与 Python 版保持一致。
const (
	EventOnStart             EventType = "on_start"
	EventOnStop              EventType = "on_stop"
	EventOnMessagePreProcess EventType = "on_message_pre_process"
	EventOnMessage           EventType = "on_message"
	EventOnPlan              EventType = "on_plan"
	EventPostLLM             EventType = "post_llm"
	EventAfterLLM            EventType = "after_llm"
	EventPostSendPreProcess  EventType = "post_send_pre_process"
	EventPostSend            EventType = "post_send"
	EventAfterSend           EventType = "after_send"
	EventUnknown             EventType = "unknown"
)

// HandlerResult 是事件处理器返回值：是否继续、修改后的消息。
type HandlerResult struct {
	Continue bool
	Message  *MaiMessages
}

// EventHandler 是事件处理器签名。
type EventHandler func(ctx context.Context, msg *MaiMessages) (HandlerResult, error)

// IPCBridge 把事件桥接到插件运行时；未启用时返回 nil。
type IPCBridge interface {
	BridgeEvent(ctx context.Context, eventType string, msg map[string]any) (bool, map[string]any, error)
}

type handlerEntry struct {
	handler   EventHandler
	name      string
	weight    int
	intercept bool
}

// EventBus 是事件总线，支持拦截型与异步型处理器。
type EventBus struct {
	mu       sync.RWMutex
	handlers map[EventType][]*handlerEntry
	bridge   IPCBridge
	tasks    sync.WaitGroup
	log      *logger.Logger
}

// NewEventBus 创建事件总线。
func NewEventBus() *EventBus {
	return &EventBus{
		handlers: make(map[EventType][]*handlerEntry),
		log:      logger.Get("event_bus"),
	}
}

// SetIPCBridge 设置插件运行时的 IPC 桥。
func (b *EventBus) SetIPCBridge(bridge IPCBridge) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bridge = bridge
}

// Subscribe 注册事件处理器；weight 越大越先执行。
func (b *EventBus) Subscribe(event EventType, name string, weight int, intercept bool, handler EventHandler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers[event] = append(b.handlers[event], &handlerEntry{
		handler: handler, name: name, weight: weight, intercept: intercept,
	})
	sort.SliceStable(b.handlers[event], func(i, j int) bool {
		return b.handlers[event][i].weight > b.handlers[event][j].weight
	})
	b.log.Debugf("注册事件 handler: %s -> %s (weight=%d, intercept=%v)", name, event, weight, intercept)
}

// Unsubscribe 取消注册指定名称的处理器。
func (b *EventBus) Unsubscribe(event EventType, name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	entries := b.handlers[event]
	for i, e := range entries {
		if e.name == name {
			b.handlers[event] = append(entries[:i], entries[i+1:]...)
			return true
		}
	}
	return false
}

// Emit 触发事件，返回是否继续与修改后的消息。
func (b *EventBus) Emit(ctx context.Context, event EventType, msg *MaiMessages) (bool, *MaiMessages, error) {
	b.mu.RLock()
	entries := append([]*handlerEntry(nil), b.handlers[event]...)
	bridge := b.bridge
	b.mu.RUnlock()

	continueFlag := true
	current := msg.DeepCopy()

	var intercepts, asyncs []*handlerEntry
	for _, e := range entries {
		if e.intercept {
			intercepts = append(intercepts, e)
		} else {
			asyncs = append(asyncs, e)
		}
	}

	for _, e := range intercepts {
		res, err := e.handler(ctx, current)
		if err != nil {
			b.log.Errorf("拦截型 handler %s 执行异常: %v", e.name, err)
			continue
		}
		if res.Message != nil {
			current = res.Message
		}
		if !res.Continue {
			continueFlag = false
			break
		}
	}

	if continueFlag {
		for _, e := range asyncs {
			entry := e
			arg := current.DeepCopy()
			b.tasks.Add(1)
			go func() {
				defer b.tasks.Done()
				if _, err := entry.handler(ctx, arg); err != nil && !errors.Is(err, context.Canceled) {
					b.log.Errorf("handler %s 异步执行异常: %v", entry.name, err)
				}
			}()
		}
	}

	if continueFlag && bridge != nil {
		var payload map[string]any
		if current != nil {
			payload = current.ToTransportDict()
		}
		newContinue, modified, err := bridge.BridgeEvent(ctx, string(event), payload)
		if err != nil {
			b.log.Warnf("桥接事件到 IPC 插件运行时失败: %v", err)
		} else {
			if !newContinue {
				continueFlag = false
			}
			if modified != nil && current != nil {
				current = current.ApplyTransportUpdate(modified)
			}
		}
	}

	return continueFlag, current, nil
}

// Wait 等待所有异步处理器完成（关闭流程使用）。
func (b *EventBus) Wait() { b.tasks.Wait() }

// HandlerCount 返回指定事件的处理器数量（测试与 WebUI 使用）。
func (b *EventBus) HandlerCount(event EventType) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.handlers[event])
}

// Default 是全局事件总线。
var Default = NewEventBus()
