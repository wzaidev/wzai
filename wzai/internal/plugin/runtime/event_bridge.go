package runtime

import (
	"context"
	"time"
)

func msDuration(ms int) time.Duration { return time.Duration(ms) * time.Millisecond }

// deepCopyMap 深拷贝 JSON 兼容的 map。
func deepCopyMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return deepCopyMap(val)
	case []any:
		cp := make([]any, len(val))
		for i, item := range val {
			cp[i] = deepCopyValue(item)
		}
		return cp
	default:
		return v
	}
}

// EventBridge 把 core.EventBus 事件桥接到插件运行时的 event handler。
//
// 对应 Python 版 host/event_dispatcher.py + integration.py 的 BridgeEvent：
// 按组件注册中心的 weight 排序（降序）调用 intercept 型处理器；
// 全部通过后再异步调用非阻塞处理器；任一 intercept 返回 continue_processing=false
// 则整个事件被拦截。
type EventBridge struct {
	groups []SupervisorGroup
	log    interface {
		Infof(format string, args ...any)
	}
}

// NewEventBridge 创建事件桥。
func NewEventBridge(groups []SupervisorGroup) *EventBridge {
	return &EventBridge{groups: groups}
}

// EventDispatchResult 是一次事件分发的结果。
type EventDispatchResult struct {
	// Continue 表示是否继续后续执行。
	Continue bool
	// ModifiedMessage 是插件修改后的消息字典（若有）。
	ModifiedMessage map[string]any
	// Errors 汇总执行失败信息。
	Errors []string
}

// DispatchEvent 分发事件到所有对应 handler。
// message 为序列化后的消息字典（可为 nil）。
func (b *EventBridge) DispatchEvent(ctx context.Context, eventType string, message map[string]any, extraArgs map[string]any) *EventDispatchResult {
	result := &EventDispatchResult{Continue: true}

	type target struct {
		invoke InvokePluginFunc
		entry  *ComponentEntry
	}
	var intercepts, asyncs []target
	for _, group := range b.groups {
		for _, entry := range group.Registry.GetEventHandlers(eventType, true, "") {
			t := target{invoke: group.Invoke, entry: entry}
			if entry.InterceptMessage {
				intercepts = append(intercepts, t)
			} else {
				asyncs = append(asyncs, t)
			}
		}
	}
	if len(intercepts) == 0 && len(asyncs) == 0 {
		return result
	}

	modified := message
	for _, t := range intercepts {
		args := map[string]any{"event_type": eventType, "message": modified}
		for k, v := range extraArgs {
			args[k] = v
		}
		invokeCtx, cancel := context.WithTimeout(ctx, msDuration(resolveEventTimeout(t.entry)))
		payload, err := t.invoke(invokeCtx, t.entry.PluginID, t.entry.Name, args, resolveEventTimeout(t.entry))
		cancel()
		if err != nil {
			result.Errors = append(result.Errors, "EventHandler "+t.entry.FullName+" 执行失败: "+err.Error())
			continue
		}
		if payload == nil {
			continue
		}
		if cp, ok := payload["continue_processing"].(bool); ok && !cp {
			result.Continue = false
			return result
		}
		if mm, ok := payload["modified_message"].(map[string]any); ok && mm != nil {
			modified = mm
			result.ModifiedMessage = mm
		}
	}

	// 非阻塞处理器并发执行，各自持有消息快照。
	for _, t := range asyncs {
		t := t
		args := map[string]any{"event_type": eventType, "message": deepCopyMap(modified)}
		for k, v := range extraArgs {
			args[k] = v
		}
		go func() {
			invokeCtx, cancel := context.WithTimeout(context.Background(), msDuration(resolveEventTimeout(t.entry)))
			defer cancel()
			if _, err := t.invoke(invokeCtx, t.entry.PluginID, t.entry.Name, args, resolveEventTimeout(t.entry)); err != nil {
				_ = err
			}
		}()
	}
	return result
}

func resolveEventTimeout(entry *ComponentEntry) int {
	if entry.TimeoutMS > 0 {
		return entry.TimeoutMS
	}
	return 30000
}

// BridgeEvent 实现 core.IPCBridge 接口的适配函数签名（便于 app 层包装）。
// eventType 与 core.EventType 字符串一一对应，Python 版映射表为恒等映射。
func BridgeEventType(eventType string) string { return eventType }
