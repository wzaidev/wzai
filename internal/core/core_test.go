package core

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBridge 是测试用的 IPC 桥。
type fakeBridge struct {
	event    string
	payload  map[string]any
	cont     bool
	modified map[string]any
	err      error
}

func (f *fakeBridge) BridgeEvent(_ context.Context, eventType string, msg map[string]any) (bool, map[string]any, error) {
	f.event = eventType
	f.payload = msg
	return f.cont, f.modified, f.err
}

// TestEventBusWeightOrdering 覆盖按权重从高到低执行。
func TestEventBusWeightOrdering(t *testing.T) {
	bus := NewEventBus()
	var order []string
	add := func(name string, weight int) {
		bus.Subscribe(EventOnMessage, name, weight, true, func(_ context.Context, _ *MaiMessages) (HandlerResult, error) {
			order = append(order, name)
			return HandlerResult{Continue: true}, nil
		})
	}
	add("low", 1)
	add("high", 10)
	add("mid", 5)

	cont, out, err := bus.Emit(context.Background(), EventOnMessage, NewMaiMessages())
	require.NoError(t, err)
	assert.True(t, cont)
	require.NotNil(t, out)
	assert.Equal(t, []string{"high", "mid", "low"}, order)
}

// TestEventBusInterceptStopsChain 覆盖拦截型 handler 终止后续执行。
func TestEventBusInterceptStopsChain(t *testing.T) {
	bus := NewEventBus()
	var asyncRan int32
	bus.Subscribe(EventOnMessage, "stop", 10, true, func(_ context.Context, _ *MaiMessages) (HandlerResult, error) {
		return HandlerResult{Continue: false}, nil
	})
	bus.Subscribe(EventOnMessage, "never", 1, true, func(_ context.Context, _ *MaiMessages) (HandlerResult, error) {
		t.Fatal("权重更低的拦截 handler 不应执行")
		return HandlerResult{Continue: true}, nil
	})
	bus.Subscribe(EventOnMessage, "async", 0, false, func(_ context.Context, _ *MaiMessages) (HandlerResult, error) {
		atomic.AddInt32(&asyncRan, 1)
		return HandlerResult{Continue: true}, nil
	})

	cont, _, err := bus.Emit(context.Background(), EventOnMessage, NewMaiMessages())
	require.NoError(t, err)
	assert.False(t, cont)

	bus.Wait()
	assert.Equal(t, int32(0), atomic.LoadInt32(&asyncRan), "被拦截时异步 handler 不应执行")
}

// TestEventBusAsyncAndWait 覆盖异步 handler 的 fire-and-forget 与 Wait。
func TestEventBusAsyncAndWait(t *testing.T) {
	bus := NewEventBus()
	var count int32
	bus.Subscribe(EventOnMessage, "async", 0, false, func(_ context.Context, _ *MaiMessages) (HandlerResult, error) {
		time.Sleep(20 * time.Millisecond)
		atomic.AddInt32(&count, 1)
		return HandlerResult{Continue: true}, nil
	})

	cont, _, err := bus.Emit(context.Background(), EventOnMessage, NewMaiMessages())
	require.NoError(t, err)
	assert.True(t, cont)

	// Wait 必须等待异步 handler 真正完成。
	bus.Wait()
	assert.Equal(t, int32(1), atomic.LoadInt32(&count))
}

// TestEventBusUnsubscribe 覆盖取消注册。
func TestEventBusUnsubscribe(t *testing.T) {
	bus := NewEventBus()
	var called int32
	bus.Subscribe(EventOnMessage, "h", 0, true, func(_ context.Context, _ *MaiMessages) (HandlerResult, error) {
		atomic.AddInt32(&called, 1)
		return HandlerResult{Continue: true}, nil
	})
	require.Equal(t, 1, bus.HandlerCount(EventOnMessage))

	require.True(t, bus.Unsubscribe(EventOnMessage, "h"))
	require.Equal(t, 0, bus.HandlerCount(EventOnMessage))

	_, _, err := bus.Emit(context.Background(), EventOnMessage, NewMaiMessages())
	require.NoError(t, err)
	assert.Equal(t, int32(0), atomic.LoadInt32(&called))
	assert.False(t, bus.Unsubscribe(EventOnMessage, "h"))
}

// TestEventBusIPCBridge 覆盖桥接调用、载荷与回写。
func TestEventBusIPCBridge(t *testing.T) {
	t.Run("modified-message", func(t *testing.T) {
		bus := NewEventBus()
		bridge := &fakeBridge{cont: true, modified: map[string]any{"plain_text": "changed"}}
		bus.SetIPCBridge(bridge)

		msg := NewMaiMessages()
		msg.PlainText = "orig"

		cont, out, err := bus.Emit(context.Background(), EventOnMessage, msg)
		require.NoError(t, err)
		assert.True(t, cont)
		require.NotNil(t, out)
		assert.Equal(t, "changed", out.PlainText)
		assert.True(t, out.ModifyFlags.PlainText)

		assert.Equal(t, string(EventOnMessage), bridge.event)
		require.NotNil(t, bridge.payload)
		assert.Equal(t, "orig", bridge.payload["plain_text"])
		assert.Contains(t, bridge.payload, "message_segments")
		assert.Contains(t, bridge.payload, "additional_data")

		// 原消息不被修改。
		assert.Equal(t, "orig", msg.PlainText)
	})

	t.Run("bridge-stops", func(t *testing.T) {
		bus := NewEventBus()
		bus.SetIPCBridge(&fakeBridge{cont: false})

		cont, _, err := bus.Emit(context.Background(), EventOnMessage, NewMaiMessages())
		require.NoError(t, err)
		assert.False(t, cont)
	})

	t.Run("bridge-error-keeps-message", func(t *testing.T) {
		bus := NewEventBus()
		bus.SetIPCBridge(&fakeBridge{cont: true, err: errors.New("boom")})

		msg := NewMaiMessages()
		msg.PlainText = "orig"
		cont, out, err := bus.Emit(context.Background(), EventOnMessage, msg)
		require.NoError(t, err)
		assert.True(t, cont)
		require.NotNil(t, out)
		assert.Equal(t, "orig", out.PlainText)
	})
}

// TestEventBusNilMessage 覆盖空消息触发。
func TestEventBusNilMessage(t *testing.T) {
	bus := NewEventBus()
	cont, out, err := bus.Emit(context.Background(), EventOnStart, nil)
	require.NoError(t, err)
	assert.True(t, cont)
	assert.Nil(t, out)
}

// TestMaiMessagesDeepCopyIsolation 覆盖深拷贝后修改副本不影响原对象。
func TestMaiMessagesDeepCopyIsolation(t *testing.T) {
	orig := NewMaiMessages()
	orig.PlainText = "p"
	orig.MessageSegments = []Seg{TextSeg("a")}
	orig.MessageBaseInfo["k"] = "v"
	orig.AdditionalData["nested"] = map[string]any{"x": 1}
	orig.AdditionalData["list"] = []any{map[string]any{"y": 2}}
	orig.LLMResponseToolCall = []ToolCall{{CallID: "c1"}}
	orig.ActionUsage = []string{"act"}

	cp := orig.DeepCopy()
	require.NotNil(t, cp)
	require.NotSame(t, orig, cp)

	cp.PlainText = "changed"
	cp.MessageSegments[0] = TextSeg("b")
	cp.MessageBaseInfo["k"] = "changed"
	cp.AdditionalData["nested"].(map[string]any)["x"] = 9
	cp.AdditionalData["list"].([]any)[0].(map[string]any)["y"] = 9
	cp.LLMResponseToolCall[0].CallID = "c2"
	cp.ActionUsage[0] = "changed"

	assert.Equal(t, "p", orig.PlainText)
	assert.Equal(t, "a", orig.MessageSegments[0].Data)
	assert.Equal(t, "v", orig.MessageBaseInfo["k"])
	assert.Equal(t, 1, orig.AdditionalData["nested"].(map[string]any)["x"])
	assert.Equal(t, 2, orig.AdditionalData["list"].([]any)[0].(map[string]any)["y"])
	assert.Equal(t, "c1", orig.LLMResponseToolCall[0].CallID)
	assert.Equal(t, "act", orig.ActionUsage[0])

	var nilMsg *MaiMessages
	assert.Nil(t, nilMsg.DeepCopy())
}

// TestApplyTransportUpdate 覆盖 IPC 回写与修改标记。
func TestApplyTransportUpdate(t *testing.T) {
	base := NewMaiMessages()
	base.PlainText = "old"

	out := base.ApplyTransportUpdate(map[string]any{
		"message_segments":       []any{map[string]any{"type": "text", "data": "hi"}},
		"plain_text":             "new",
		"llm_prompt":             "p",
		"llm_response_content":   "c",
		"llm_response_reasoning": "r",
		"ignored":                "x",
	})
	require.NotNil(t, out)
	require.NotSame(t, base, out)

	assert.Equal(t, "new", out.PlainText)
	require.Len(t, out.MessageSegments, 1)
	assert.Equal(t, "text", out.MessageSegments[0].Type)
	assert.Equal(t, "hi", out.MessageSegments[0].Data)
	require.NotNil(t, out.LLMPrompt)
	assert.Equal(t, "p", *out.LLMPrompt)
	require.NotNil(t, out.LLMResponseContent)
	assert.Equal(t, "c", *out.LLMResponseContent)
	require.NotNil(t, out.LLMResponseReasoning)
	assert.Equal(t, "r", *out.LLMResponseReasoning)

	assert.True(t, out.ModifyFlags.MessageSegments)
	assert.True(t, out.ModifyFlags.PlainText)
	assert.True(t, out.ModifyFlags.LLMPrompt)
	assert.True(t, out.ModifyFlags.LLMResponseContent)
	assert.True(t, out.ModifyFlags.LLMResponseReasoning)

	// 原消息保持不变。
	assert.Equal(t, "old", base.PlainText)
	assert.False(t, base.ModifyFlags.PlainText)

	// nil 接收者也能构造新消息。
	var nilMsg *MaiMessages
	out2 := nilMsg.ApplyTransportUpdate(map[string]any{"plain_text": "x"})
	require.NotNil(t, out2)
	assert.Equal(t, "x", out2.PlainText)
}

// TestToTransportDict 覆盖传输字典包含全部字段。
func TestToTransportDict(t *testing.T) {
	raw := "raw"
	stream := "stream"
	prompt := "prompt"
	content := "content"
	reasoning := "reasoning"
	model := "model"

	m := NewMaiMessages()
	m.RawMessage = &raw
	m.StreamID = &stream
	m.LLMPrompt = &prompt
	m.LLMResponseContent = &content
	m.LLMResponseReasoning = &reasoning
	m.LLMResponseModel = &model
	m.IsGroupMessage = true
	m.PlainText = "plain"
	m.MessageSegments = []Seg{TextSeg("t")}
	m.MessageBaseInfo["a"] = 1
	m.LLMResponseToolCall = []ToolCall{{CallID: "c"}}
	m.ActionUsage = []string{"u"}
	m.AdditionalData["b"] = 2

	d := m.ToTransportDict()
	require.Len(t, d, 14)
	for _, key := range []string{
		"message_segments", "message_base_info", "plain_text", "raw_message",
		"is_group_message", "is_private_message", "stream_id", "llm_prompt",
		"llm_response_content", "llm_response_reasoning", "llm_response_model",
		"llm_response_tool_call", "action_usage", "additional_data",
	} {
		assert.Contains(t, d, key)
	}
	assert.Equal(t, m.PlainText, d["plain_text"])
	assert.Equal(t, m.MessageSegments, d["message_segments"])
	assert.Equal(t, m.MessageBaseInfo, d["message_base_info"])
	assert.Equal(t, m.AdditionalData, d["additional_data"])
	assert.Equal(t, m.RawMessage, d["raw_message"])
	assert.Equal(t, m.IsGroupMessage, d["is_group_message"])

	var nilMsg *MaiMessages
	assert.Nil(t, nilMsg.ToTransportDict())
}

// TestTextSegAndHashBytes 覆盖文本段构造与 SHA-256 摘要。
func TestTextSegAndHashBytes(t *testing.T) {
	assert.Equal(t, Seg{Type: "text", Data: "你好"}, TextSeg("你好"))
	// "abc" 的标准 SHA-256。
	assert.Equal(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", HashBytes([]byte("abc")))
}
