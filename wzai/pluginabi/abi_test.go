package pluginabi_test

// pluginabi 契约测试：版本协商、缺失符号、信封校验。
//
// 这些是宿主与原生插件之间的边界，任何一条松掉都会让第三方插件
// 把宿主带崩（版本错位 → 结构体解析错；缺符号 → 空指针调用）。

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/pluginabi"
)

// fakeResolver 是符号查找的测试替身。
type fakeResolver struct {
	symbols map[string]uintptr
	err     error
}

func (f fakeResolver) LookupSymbol(name string) (uintptr, error) {
	if f.err != nil {
		return 0, f.err
	}
	addr, ok := f.symbols[name]
	if !ok {
		return 0, errors.New("symbol not found: " + name)
	}
	return addr, nil
}

// TestNegotiateVersion 覆盖版本协商的成功与失败路径。
func TestNegotiateVersion(t *testing.T) {
	host := pluginabi.HostVersion()
	require.Equal(t, uint64(pluginabi.ABIVersion), host.ABI)
	require.Equal(t, uint64(pluginabi.SchemaVersion), host.Schema)

	tests := []struct {
		name    string
		plugin  pluginabi.Version
		wantErr error
	}{
		{
			name:   "完全一致",
			plugin: pluginabi.Version{ABI: pluginabi.ABIVersion, Schema: pluginabi.SchemaVersion},
		},
		{
			name:   "schema 更旧（宿主向前兼容）",
			plugin: pluginabi.Version{ABI: pluginabi.ABIVersion, Schema: 0},
		},
		{
			name:    "abi 版本不一致",
			plugin:  pluginabi.Version{ABI: pluginabi.ABIVersion + 1, Schema: pluginabi.SchemaVersion},
			wantErr: pluginabi.ErrABIVersionMismatch,
		},
		{
			name:    "abi 版本为 0",
			plugin:  pluginabi.Version{ABI: 0, Schema: pluginabi.SchemaVersion},
			wantErr: pluginabi.ErrABIVersionMismatch,
		},
		{
			name:    "schema 超出宿主支持范围",
			plugin:  pluginabi.Version{ABI: pluginabi.ABIVersion, Schema: pluginabi.SchemaVersion + 1},
			wantErr: pluginabi.ErrSchemaVersionMismatch,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := pluginabi.Negotiate(tt.plugin)
			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, tt.wantErr)
			// 错误信息里必须带上双方版本号，方便排查。
			assert.Contains(t, err.Error(), "host=")
			assert.Contains(t, err.Error(), "plugin=")
		})
	}
}

// TestRequireSymbolMissing 覆盖缺失符号的错误路径。
func TestRequireSymbolMissing(t *testing.T) {
	resolver := fakeResolver{symbols: map[string]uintptr{"plugin_call": 0x1000}}

	addr, err := pluginabi.RequireSymbol(resolver, "plugin_call")
	require.NoError(t, err)
	assert.Equal(t, uintptr(0x1000), addr)

	_, err = pluginabi.RequireSymbol(resolver, "plugin_shutdown")
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrSymbolMissing)
	assert.Contains(t, err.Error(), "plugin_shutdown", "错误信息必须指出缺哪个符号")

	// 解析器本身不可用
	_, err = pluginabi.RequireSymbol(nil, "plugin_call")
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrSymbolMissing)

	// 符号名为空
	_, err = pluginabi.RequireSymbol(resolver, "")
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrSymbolMissing)

	// 解析成功但地址为 0 —— 同样按缺失处理，绝不能把 0 地址交给调用方。
	zero := fakeResolver{symbols: map[string]uintptr{"plugin_call": 0}}
	_, err = pluginabi.RequireSymbol(zero, "plugin_call")
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrSymbolMissing)
}

// TestRequestEnvelopeRoundTrip 验证请求/响应信封的编解码。
func TestRequestEnvelopeRoundTrip(t *testing.T) {
	payload := json.RawMessage(`{"bot_id":"b1"}`)
	raw, err := pluginabi.MarshalRequest(pluginabi.RPCRequest{
		ID:      "req-1",
		Method:  pluginabi.MethodAdapterSend,
		Payload: payload,
	})
	require.NoError(t, err)

	req, err := pluginabi.UnmarshalRequest(raw)
	require.NoError(t, err)
	assert.Equal(t, "req-1", req.ID)
	assert.Equal(t, pluginabi.MethodAdapterSend, req.Method)
	assert.JSONEq(t, `{"bot_id":"b1"}`, string(req.Payload))
}

// TestEnvelopeRejectsInvalidInput 覆盖信封校验的失败路径。
func TestEnvelopeRejectsInvalidInput(t *testing.T) {
	// method 为空的请求
	_, err := pluginabi.MarshalRequest(pluginabi.RPCRequest{ID: "1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrInvalidEnvelope)

	// 解析空 method
	_, err = pluginabi.UnmarshalRequest([]byte(`{"id":"1","method":""}`))
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrInvalidEnvelope)

	// 非法 JSON
	_, err = pluginabi.UnmarshalRequest([]byte(`{`))
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrInvalidEnvelope)

	// 超大负载
	big := make([]byte, pluginabi.MaxPayloadBytes+1)
	_, err = pluginabi.UnmarshalRequest(big)
	require.Error(t, err)
	assert.ErrorIs(t, err, pluginabi.ErrInvalidEnvelope)
	assert.Contains(t, err.Error(), "exceeds limit")

	// 响应里的 error 字段转成 Go error
	resp, err := pluginabi.UnmarshalResponse([]byte(`{"id":"1","error":"boom"}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
	assert.Equal(t, "1", resp.ID)

	// 正常响应
	resp, err = pluginabi.UnmarshalResponse([]byte(`{"id":"1","result":{"ok":true}}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"ok":true}`, string(resp.Result))
}

// TestMethodNamesAreDistinct 保证方法名不重复（协议里重复即歧义）。
func TestMethodNamesAreDistinct(t *testing.T) {
	methods := []string{
		pluginabi.MethodPluginRegister, pluginabi.MethodPluginSetup, pluginabi.MethodPluginShutdown,
		pluginabi.MethodEventDispatch, pluginabi.MethodHostReply, pluginabi.MethodHostSend,
		pluginabi.MethodHostLog, pluginabi.MethodHostGetConfig, pluginabi.MethodHostGetPluginConfig,
		pluginabi.MethodHostGetService, pluginabi.MethodHostScreenshot,
		pluginabi.MethodHostAPI, pluginabi.MethodHostRuntimeInfo,
		pluginabi.MethodPluginPoll,
		pluginabi.MethodAdapterValidate, pluginabi.MethodAdapterStart,
		pluginabi.MethodAdapterStop, pluginabi.MethodAdapterInstances, pluginabi.MethodAdapterSend,
		pluginabi.MethodAdapterAPI, pluginabi.MethodAdapterEmit,
	}
	seen := map[string]bool{}
	for _, m := range methods {
		require.NotEmpty(t, m)
		assert.False(t, seen[m], "方法名重复: %s", m)
		seen[m] = true
	}
	assert.True(t, strings.HasPrefix(pluginabi.MethodPluginRegister, "plugin."))
}
