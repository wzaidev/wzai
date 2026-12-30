package pluginabi

// 契约层的负载上限与全字段往返测试。
//
// 上一轮已经覆盖版本协商、符号查找与基本信封校验，这里专门盯两件事：
//
//  1. 负载上限：正好等于 MaxPayloadBytes 必须放行，超一字节必须拦下；
//     而且必须**先判大小再解析 JSON** —— 否则一块超大且非法的负载会先
//     白跑一遍解析，白白吃掉 CPU 和内存。
//  2. 全字段往返：RPCRequest / RPCResponse 的每个字段都要能原样回来，
//     并且“空值”与“字段缺失”的区别要保持住（协议里 payload / result /
//     error 都是 omitempty，缺失与空串在下游是两种语义）。
//
// 说明：当前契约结构体没有时间戳字段——RPCRequest 是 {ID, Method, Payload}，
// RPCResponse 是 {ID, Result, Error}，所以往返用例覆盖的就是这三个/三个字段。

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// envelopeOfSize 构造一个长度恰好为 n 的合法请求信封。
// 用于把“整封信封的大小”精确顶到上限边界上。
func envelopeOfSize(n int) []byte {
	const shell = `{"id":"1","method":"m","payload":""}`
	pad := n - len(shell)
	if pad < 0 {
		pad = 0
	}
	return []byte(`{"id":"1","method":"m","payload":"` + strings.Repeat("a", pad) + `"}`)
}

// TestEnvelopePayloadSizeLimit 覆盖负载大小上限的边界与拦截顺序。
func TestEnvelopePayloadSizeLimit(t *testing.T) {
	// ---- 发送侧：负载正好等于上限 → 放行 ----
	exactPayload := json.RawMessage(`"` + strings.Repeat("a", MaxPayloadBytes-2) + `"`)
	require.Len(t, exactPayload, MaxPayloadBytes)

	raw, err := MarshalRequest(RPCRequest{ID: "1", Method: MethodPluginRegister, Payload: exactPayload})
	require.NoError(t, err, "正好等于上限的负载必须放行")
	assert.NotEmpty(t, raw)

	// ---- 发送侧：负载超一字节 → 拦下 ----
	overPayload := json.RawMessage(`"` + strings.Repeat("a", MaxPayloadBytes-1) + `"`)
	require.Len(t, overPayload, MaxPayloadBytes+1)

	_, err = MarshalRequest(RPCRequest{ID: "1", Method: MethodPluginRegister, Payload: overPayload})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidEnvelope)
	assert.Contains(t, err.Error(), "exceeds limit")

	// ---- 接收侧：整封信封正好等于上限 → 放行 ----
	exact := envelopeOfSize(MaxPayloadBytes)
	require.Len(t, exact, MaxPayloadBytes)

	req, err := UnmarshalRequest(exact)
	require.NoError(t, err, "正好等于上限的信封必须放行")
	assert.Equal(t, "m", req.Method)
	assert.Equal(t, "1", req.ID)

	// ---- 接收侧：整封信封超一字节 → 拦下 ----
	over := envelopeOfSize(MaxPayloadBytes + 1)
	require.Len(t, over, MaxPayloadBytes+1)

	_, err = UnmarshalRequest(over)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidEnvelope)
	assert.Contains(t, err.Error(), "exceeds limit")

	_, err = UnmarshalResponse(over)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidEnvelope)
	assert.Contains(t, err.Error(), "exceeds limit")

	// ---- 关键：先判大小、再解析 JSON ----
	// 一块超大且完全不是 JSON 的负载，报的必须是大小错误，而不是解析错误；
	// 否则攻击者可以用超大非法负载逼宿主反复跑解析。
	junk := bytes.Repeat([]byte("x"), MaxPayloadBytes+1)

	_, err = UnmarshalRequest(junk)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidEnvelope)
	assert.Contains(t, err.Error(), "exceeds limit")
	assert.NotContains(t, err.Error(), "invalid character", "大小检查必须早于 JSON 解析")

	_, err = UnmarshalResponse(junk)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidEnvelope)
	assert.Contains(t, err.Error(), "exceeds limit")
	assert.NotContains(t, err.Error(), "invalid character", "大小检查必须早于 JSON 解析")
}

// TestEnvelopeRoundTripWithEveryField 覆盖请求/响应全字段的 JSON 往返。
func TestEnvelopeRoundTripWithEveryField(t *testing.T) {
	// ---- 请求：ID / Method / Payload 三个字段全带，且要原样回来 ----
	payload := json.RawMessage(`{"bot_id":"b1","action":"send","params":{"n":1}}`)
	req := RPCRequest{ID: "req-1", Method: MethodAdapterSend, Payload: payload}

	raw, err := json.Marshal(req)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"id"`)
	assert.Contains(t, string(raw), `"method"`)
	assert.Contains(t, string(raw), `"payload"`)

	var gotReq RPCRequest
	require.NoError(t, json.Unmarshal(raw, &gotReq))
	assert.Equal(t, req.ID, gotReq.ID)
	assert.Equal(t, req.Method, gotReq.Method)
	assert.Equal(t, string(req.Payload), string(gotReq.Payload), "payload 必须逐字节保留")

	// ---- 请求：空 payload → JSON 里没有 payload 键，解回来也是空 ----
	raw, err = json.Marshal(RPCRequest{ID: "req-2", Method: MethodPluginSetup})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "payload", "空 payload 不应出现在 JSON 里")

	var emptyReq RPCRequest
	require.NoError(t, json.Unmarshal(raw, &emptyReq))
	assert.Equal(t, "req-2", emptyReq.ID)
	assert.Equal(t, MethodPluginSetup, emptyReq.Method)
	assert.Empty(t, emptyReq.Payload)
	assert.Nil(t, emptyReq.Payload, "缺失的 payload 解回来应是 nil，而不是空切片")

	// ---- 响应：result 与 error 同时存在，两者都要原样回来 ----
	resp := RPCResponse{
		ID:     "resp-1",
		Result: json.RawMessage(`{"ok":true}`),
		Error:  "partial failure",
	}
	raw, err = json.Marshal(resp)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"result"`)
	assert.Contains(t, string(raw), `"error"`)

	var gotResp RPCResponse
	require.NoError(t, json.Unmarshal(raw, &gotResp))
	assert.Equal(t, resp.ID, gotResp.ID)
	assert.Equal(t, string(resp.Result), string(gotResp.Result))
	assert.Equal(t, resp.Error, gotResp.Error)

	// UnmarshalResponse 在 error 非空时返回错误，但字段照样解出来：
	// 调用方往往还需要拿到 id/result 去做日志或补偿。
	decoded, err := UnmarshalResponse(raw)
	require.Error(t, err)
	assert.Equal(t, resp.Error, err.Error())
	assert.Equal(t, resp.ID, decoded.ID)
	assert.Equal(t, string(resp.Result), string(decoded.Result))

	// ---- 响应：空 error / 空 result → 两个键都不出现 ----
	raw, err = json.Marshal(RPCResponse{ID: "resp-2"})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "error")
	assert.NotContains(t, string(raw), "result")

	var emptyResp RPCResponse
	require.NoError(t, json.Unmarshal(raw, &emptyResp))
	assert.Equal(t, "resp-2", emptyResp.ID)
	assert.Empty(t, emptyResp.Error)
	assert.Empty(t, emptyResp.Result)

	// ---- 表驱动：每个协议方法名都要能原样往返 ----
	methods := []string{
		MethodPluginRegister, MethodPluginSetup, MethodPluginShutdown,
		MethodEventDispatch, MethodHostReply, MethodHostSend, MethodHostLog,
		MethodHostGetConfig, MethodHostGetPluginConfig, MethodHostGetService,
		MethodHostScreenshot, MethodHostAPI, MethodHostRuntimeInfo,
		MethodPluginPoll,
		MethodAdapterValidate, MethodAdapterStart, MethodAdapterStop,
		MethodAdapterInstances, MethodAdapterSend, MethodAdapterAPI,
		MethodAdapterEmit,
	}
	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			in := RPCRequest{ID: "id-" + method, Method: method, Payload: json.RawMessage(`{}`)}
			raw, err := json.Marshal(in)
			require.NoError(t, err)

			out, err := UnmarshalRequest(raw)
			require.NoError(t, err)
			assert.Equal(t, in.ID, out.ID)
			assert.Equal(t, in.Method, out.Method)
			assert.Equal(t, string(in.Payload), string(out.Payload))
		})
	}
}
