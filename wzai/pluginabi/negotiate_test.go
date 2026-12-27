package pluginabi

// 契约层的版本协商边界与符号查找错误信息测试。
//
// 上一轮已经覆盖了协商与符号查找的基本路径，这里专门盯两件事：
//
//  1. 版本协商的兼容边界：ABI 版本必须与宿主完全一致（结构体布局变了就
//     没法工作）；schema 版本允许比宿主旧（宿主向前兼容旧插件），比宿主新
//     必须拦下，否则宿主会按旧结构解析新负载；
//  2. 符号查找的失败信息：每一种失败模式都要能指出是哪个符号出了问题，
//     并且都能用 errors.Is(err, ErrSymbolMissing) 判定，方便调用方分支处理。

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubResolver 是符号查找的测试替身。
type stubResolver struct {
	addr uintptr
	err  error
}

// LookupSymbol 返回预设的地址或错误。
func (s stubResolver) LookupSymbol(name string) (uintptr, error) {
	if s.err != nil {
		return 0, s.err
	}
	return s.addr, nil
}

// TestNegotiateAcceptsCurrentAndOlderSchema 覆盖版本协商的兼容边界。
func TestNegotiateAcceptsCurrentAndOlderSchema(t *testing.T) {
	host := HostVersion()
	require.Equal(t, uint64(ABIVersion), host.ABI, "宿主 ABI 版本必须与常量一致")
	require.Equal(t, uint64(SchemaVersion), host.Schema, "宿主 schema 版本必须与常量一致")

	tests := []struct {
		name    string
		plugin  Version
		wantErr error
	}{
		{
			name:   "完全一致",
			plugin: Version{ABI: ABIVersion, Schema: SchemaVersion},
		},
		{
			name:   "schema 更旧（宿主向前兼容旧插件）",
			plugin: Version{ABI: ABIVersion, Schema: SchemaVersion - 1},
		},
		{
			name:    "schema 更新（宿主按旧结构解析会出错）",
			plugin:  Version{ABI: ABIVersion, Schema: SchemaVersion + 1},
			wantErr: ErrSchemaVersionMismatch,
		},
		{
			name:    "ABI 不同",
			plugin:  Version{ABI: ABIVersion + 1, Schema: SchemaVersion},
			wantErr: ErrABIVersionMismatch,
		},
		{
			name:    "ABI 为 0",
			plugin:  Version{ABI: 0, Schema: SchemaVersion},
			wantErr: ErrABIVersionMismatch,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Negotiate(tt.plugin)
			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, tt.wantErr, "必须能用哨兵错误判定失败原因")
			// 错误信息里要带上双方版本号，排查时一眼看出差在哪。
			assert.Contains(t, err.Error(), "host=")
			assert.Contains(t, err.Error(), "plugin=")
		})
	}
}

// TestRequireSymbolErrorMessages 覆盖符号查找失败时的错误信息与哨兵语义。
func TestRequireSymbolErrorMessages(t *testing.T) {
	const sym = "plugin_call"

	tests := []struct {
		name     string
		resolver SymbolResolver
		symbol   string
		wantName string // 错误信息里必须出现的符号名（符号名为空的场景除外）
		wantMsg  string // 错误信息里必须出现的其它片段
	}{
		{
			name:     "符号名为空",
			resolver: stubResolver{addr: 0x1000},
			symbol:   "",
			// 符号名本身是空串，没法“提到名字”，改为说明名字缺失这件事。
			wantMsg: "empty symbol name",
		},
		{
			name:     "解析器为空",
			resolver: nil,
			symbol:   sym,
			wantName: sym,
			wantMsg:  "no resolver",
		},
		{
			name:     "解析器报错",
			resolver: stubResolver{err: errors.New("dlsym failed")},
			symbol:   sym,
			wantName: sym,
			wantMsg:  "dlsym failed",
		},
		{
			name:     "空地址",
			resolver: stubResolver{addr: 0},
			symbol:   sym,
			wantName: sym,
			wantMsg:  "null address",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr, err := RequireSymbol(tt.resolver, tt.symbol)
			require.Error(t, err)
			assert.Zero(t, addr, "失败时不得返回可用的符号地址")
			assert.ErrorIs(t, err, ErrSymbolMissing, "调用方必须能用哨兵错误分支处理")
			assert.True(t, errors.Is(err, ErrSymbolMissing), "errors.Is 也必须能判定为缺符号")
			assert.Contains(t, err.Error(), ErrSymbolMissing.Error(), "错误信息应带上哨兵错误原文")
			if tt.wantName != "" {
				assert.Contains(t, err.Error(), tt.wantName, "错误信息必须指出是哪个符号")
			}
			assert.Contains(t, err.Error(), tt.wantMsg, "错误信息必须说明失败原因")
		})
	}

	// 成功路径：地址原样返回，不产生错误。
	addr, err := RequireSymbol(stubResolver{addr: 0x2000}, sym)
	require.NoError(t, err)
	assert.Equal(t, uintptr(0x2000), addr)
}
