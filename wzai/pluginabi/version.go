package pluginabi

// 本文件是宿主与原生插件之间的「版本协商 + 符号查找 + 信封校验」契约。
//
// 约定（宿主与插件都必须遵守）：
//   - ABI 版本必须完全一致：ABI 结构体布局变了，旧插件直接无法工作；
//   - schema 版本允许插件更旧（宿主向前兼容），但插件更新时必须拒绝，
//     否则宿主会按旧结构解析新负载，得到错乱的数据；
//   - 宿主必需的导出符号缺失时，插件加载必须失败并给出可读的错误，
//     不能带着 0 地址继续跑。

import (
	"encoding/json"
	"errors"
	"fmt"
)

// 版本协商 / 符号查找相关的哨兵错误（用 errors.Is 判定）。
var (
	// ErrABIVersionMismatch 表示插件与宿主协商出的 ABI 版本不一致。
	ErrABIVersionMismatch = errors.New("pluginabi: abi version mismatch")
	// ErrSchemaVersionMismatch 表示插件声明的 schema 版本超出宿主支持范围。
	ErrSchemaVersionMismatch = errors.New("pluginabi: schema version mismatch")
	// ErrSymbolMissing 表示插件缺少宿主必需的导出符号。
	ErrSymbolMissing = errors.New("pluginabi: required symbol missing")
	// ErrInvalidEnvelope 表示 JSON-RPC 信封缺少必填字段或超过大小上限。
	ErrInvalidEnvelope = errors.New("pluginabi: invalid envelope")
)

// MaxPayloadBytes 是单个 JSON-RPC 负载的大小上限（8 MiB）。
// 插件属于不可信输入，超大负载会直接吃掉宿主内存。
const MaxPayloadBytes = 8 << 20

// Version 描述一端（宿主或插件）的契约版本。
type Version struct {
	ABI    uint64 `json:"abi"`
	Schema uint64 `json:"schema"`
}

// HostVersion 返回宿主支持的契约版本。
func HostVersion() Version {
	return Version{ABI: ABIVersion, Schema: SchemaVersion}
}

// Negotiate 校验插件声明的版本是否与宿主兼容。
//
// ABI 版本必须与宿主完全一致；schema 版本允许比宿主旧（宿主向前兼容旧插件），
// 比宿主新则拒绝，避免宿主按旧结构解析新负载。
func Negotiate(plugin Version) error {
	host := HostVersion()
	if plugin.ABI != host.ABI {
		return fmt.Errorf("%w: host=%d plugin=%d", ErrABIVersionMismatch, host.ABI, plugin.ABI)
	}
	if plugin.Schema > host.Schema {
		return fmt.Errorf("%w: host=%d plugin=%d", ErrSchemaVersionMismatch, host.Schema, plugin.Schema)
	}
	return nil
}

// SymbolResolver 解析插件导出的符号地址。
// 实现方可以是动态库句柄（dlsym / GetProcAddress）或测试替身。
type SymbolResolver interface {
	LookupSymbol(name string) (uintptr, error)
}

// RequireSymbol 解析宿主必需的符号。
//
// 符号缺失、解析器为空或返回空地址时，统一返回带符号名的
// ErrSymbolMissing 错误，调用方据此拒绝加载该插件。
func RequireSymbol(r SymbolResolver, name string) (uintptr, error) {
	if name == "" {
		return 0, fmt.Errorf("%w: empty symbol name", ErrSymbolMissing)
	}
	if r == nil {
		return 0, fmt.Errorf("%w: %s (no resolver)", ErrSymbolMissing, name)
	}
	addr, err := r.LookupSymbol(name)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %v", ErrSymbolMissing, name, err)
	}
	if addr == 0 {
		return 0, fmt.Errorf("%w: %s (null address)", ErrSymbolMissing, name)
	}
	return addr, nil
}

// MarshalRequest 序列化请求信封。
// method 为空说明调用方还没想清楚要调什么，直接报错比发出废请求好。
func MarshalRequest(req RPCRequest) ([]byte, error) {
	if req.Method == "" {
		return nil, fmt.Errorf("%w: empty method", ErrInvalidEnvelope)
	}
	if len(req.Payload) > MaxPayloadBytes {
		return nil, fmt.Errorf("%w: payload %d bytes exceeds limit %d", ErrInvalidEnvelope, len(req.Payload), MaxPayloadBytes)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidEnvelope, err)
	}
	return raw, nil
}

// UnmarshalRequest 解析并校验请求信封。
//
// 失败时一律返回**零值**：信封来自不可信的插件，解析或校验失败时把半截内容
// 一起返回，调用方一旦误用就会把插件的部分数据带进宿主。
func UnmarshalRequest(data []byte) (RPCRequest, error) {
	var req RPCRequest
	if err := checkPayloadSize(data); err != nil {
		return RPCRequest{}, err
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return RPCRequest{}, fmt.Errorf("%w: %v", ErrInvalidEnvelope, err)
	}
	if req.Method == "" {
		return RPCRequest{}, fmt.Errorf("%w: empty method", ErrInvalidEnvelope)
	}
	return req, nil
}

// UnmarshalResponse 解析响应信封。
// 插件用 error 字段表达失败，这里统一转成 error，调用方不必重复判断。
//
// 注意区分两种失败：
//   - 信封本身不合法（超限 / JSON 畸形）：返回零值，不带任何半截内容；
//   - 信封合法但插件自报失败（error 字段非空）：保留已解析出的 id/result，
//     调用方常需要它们做日志与补偿。
func UnmarshalResponse(data []byte) (RPCResponse, error) {
	var resp RPCResponse
	if err := checkPayloadSize(data); err != nil {
		return RPCResponse{}, err
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return RPCResponse{}, fmt.Errorf("%w: %v", ErrInvalidEnvelope, err)
	}
	if resp.Error != "" {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// checkPayloadSize 校验负载大小上限。
func checkPayloadSize(data []byte) error {
	if len(data) > MaxPayloadBytes {
		return fmt.Errorf("%w: payload %d bytes exceeds limit %d", ErrInvalidEnvelope, len(data), MaxPayloadBytes)
	}
	return nil
}
