package pluginabi

// 契约层的安全边界测试：信封的大小/畸形输入，以及版本协商的确定性。
//
// 两条不变式：
//
//  1. 不可信输入（插件发来的信封）要么被完整接受，要么被完整拒绝：
//     超大负载与畸形 JSON 都必须报错，且**不得**在错误旁边返回半截内容 ——
//     半截内容一旦被调用方误用，就等于让插件的部分数据混进宿主。
//  2. 版本协商必须由宿主侧给出确定结论：版本对不上就拒绝，错误信息里
//     同时写明宿主与插件的版本号，排查时一眼能看出差在哪。
//
// 说明：envelope_limits_test.go 钉的是“上限边界与检查顺序”，negotiate_test.go
// 钉的是“接受/拒绝的取值集合”；这里补的是“拒绝时不得半接受”与
// “协商结论的确定性与报告方”。

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEnvelopeRejectsOversizedOrMalformedPayload 验证超大/畸形信封被完整拒绝。
func TestEnvelopeRejectsOversizedOrMalformedPayload(t *testing.T) {
	limit := strconv.Itoa(MaxPayloadBytes)

	t.Run("发送侧：负载超过上限", func(t *testing.T) {
		raw, err := MarshalRequest(RPCRequest{
			ID:      "1",
			Method:  MethodPluginRegister,
			Payload: json.RawMessage(`"` + strings.Repeat("a", MaxPayloadBytes-1) + `"`),
		})
		require.Error(t, err, "超过上限的负载必须被拒绝")
		assert.ErrorIs(t, err, ErrInvalidEnvelope)
		assert.Empty(t, raw, "被拒绝的信封不得返回任何内容")
		assert.Contains(t, err.Error(), "exceeds limit", "错误信息必须点名上限")
		assert.Contains(t, err.Error(), limit, "错误信息必须给出上限数值")
	})

	t.Run("接收侧：整封信封超过上限", func(t *testing.T) {
		oversized := make([]byte, MaxPayloadBytes+1)

		req, err := UnmarshalRequest(oversized)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrInvalidEnvelope)
		assert.Equal(t, RPCRequest{}, req, "被拒绝的信封不得返回半截请求")
		assert.Contains(t, err.Error(), "exceeds limit")
		assert.Contains(t, err.Error(), limit)

		resp, err := UnmarshalResponse(oversized)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrInvalidEnvelope)
		assert.Equal(t, RPCResponse{}, resp, "被拒绝的信封不得返回半截响应")
	})

	t.Run("接收侧：JSON 畸形不得半接受", func(t *testing.T) {
		cases := []struct {
			name string
			data string
		}{
			{name: "截断的 JSON", data: `{"id":"x","method":"m","payload":`},
			{name: "顶层之后的垃圾", data: `{"id":"x","method":"m"} trailing`},
			{name: "payload 不是合法 JSON", data: `{"id":"x","method":"m","payload":{"a":}}`},
			{name: "根本不是 JSON", data: `not-json`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req, err := UnmarshalRequest([]byte(tc.data))
				require.Error(t, err, "畸形 JSON 必须被拒绝")
				assert.ErrorIs(t, err, ErrInvalidEnvelope)
				assert.Equal(t, RPCRequest{}, req, "解析失败不得返回半截请求")

				resp, err := UnmarshalResponse([]byte(tc.data))
				require.Error(t, err, "畸形 JSON 必须被拒绝")
				assert.ErrorIs(t, err, ErrInvalidEnvelope)
				assert.Equal(t, RPCResponse{}, resp, "解析失败不得返回半截响应")
			})
		}
	})

	t.Run("缺少 method 的信封", func(t *testing.T) {
		req, err := UnmarshalRequest([]byte(`{"id":"x","payload":{}}`))
		require.Error(t, err, "缺少 method 的信封必须被拒绝")
		assert.ErrorIs(t, err, ErrInvalidEnvelope)
		assert.Equal(t, RPCRequest{}, req, "校验失败不得返回半截请求")
	})
}

// TestNegotiationRejectsMismatchedVersions 验证版本协商由宿主侧确定地拒绝。
func TestNegotiationRejectsMismatchedVersions(t *testing.T) {
	host := HostVersion()

	t.Run("ABI 不一致：宿主侧报出双方版本", func(t *testing.T) {
		plugin := Version{ABI: host.ABI + 1, Schema: host.Schema}
		err := Negotiate(plugin)
		require.Error(t, err, "版本对不上的握手必须被拒绝")
		assert.ErrorIs(t, err, ErrABIVersionMismatch)

		// 报告方是宿主：host= 是宿主版本，plugin= 是插件版本。
		assert.Contains(t, err.Error(), fmt.Sprintf("host=%d", host.ABI))
		assert.Contains(t, err.Error(), fmt.Sprintf("plugin=%d", plugin.ABI))

		// 同样的输入必须给出同样的结论（确定性）。
		again := Negotiate(plugin)
		require.Error(t, again)
		assert.Equal(t, err.Error(), again.Error(), "协商结论必须确定，不能时好时坏")
	})

	t.Run("schema 更新：宿主侧报出双方版本", func(t *testing.T) {
		plugin := Version{ABI: host.ABI, Schema: host.Schema + 1}
		err := Negotiate(plugin)
		require.Error(t, err, "插件更新的 schema 必须被拒绝")
		assert.ErrorIs(t, err, ErrSchemaVersionMismatch)
		assert.Contains(t, err.Error(), fmt.Sprintf("host=%d", host.Schema))
		assert.Contains(t, err.Error(), fmt.Sprintf("plugin=%d", plugin.Schema))
	})

	t.Run("两边都不一致时优先报 ABI", func(t *testing.T) {
		err := Negotiate(Version{ABI: host.ABI + 1, Schema: host.Schema + 1})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrABIVersionMismatch, "ABI 不一致优先于 schema 不一致")
	})

	t.Run("一致或 schema 更旧则放行", func(t *testing.T) {
		require.NoError(t, Negotiate(host), "与宿主完全一致的版本必须放行")
		require.NoError(t, Negotiate(Version{ABI: host.ABI, Schema: 0}),
			"schema 更旧的插件应当被放行（宿主向前兼容）")
	})
}
