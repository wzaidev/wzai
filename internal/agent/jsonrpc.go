// 本文件对应 Python 版 acp.py 中的 JSON-RPC 2.0 消息处理。
//
// Python 版直接使用 dict 读写 JSON；Go 版用结构体保留原始 ID/Params，
// 以便同时处理请求、响应、通知和错误对象。

package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// JSONRPCVersion 是 ACP 唯一接受的 JSON-RPC 版本。
const JSONRPCVersion = "2.0"

// 标准 JSON-RPC 错误码。
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// RPCError 是 JSON-RPC 错误对象。
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error 实现 error 接口。
func (e *RPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if len(e.Data) > 0 {
		return fmt.Sprintf("ACP 错误 %d: %s: %s", e.Code, e.Message, string(e.Data))
	}
	return fmt.Sprintf("ACP 错误 %d: %s", e.Code, e.Message)
}

// ACPRequestError 表示对端已明确返回错误，与断线/超时的“结果未知”区分。
// 对应 Python 版 acp.ACPRequestError。
type ACPRequestError struct {
	ErrorData RPCError `json:"error"`
	// AuthMethods 用于 -32000 认证错误补充登录方式指引。
	AuthMethods []map[string]any `json:"-"`
}

// IsAuthRequired 报告错误码是否为 ACP 认证失败（-32000）。
func (e *ACPRequestError) IsAuthRequired() bool {
	return e.ErrorData.Code == ACPAuthRequiredCode
}

// Error 实现 error 接口，消息格式与 Python 版一致。
func (e *ACPRequestError) Error() string {
	if len(e.AuthMethods) > 0 && e.IsAuthRequired() {
		payload := map[string]any{
			"code":    e.ErrorData.Code,
			"message": e.ErrorData.Message,
		}
		if len(e.ErrorData.Data) > 0 {
			var data any
			dec := json.NewDecoder(bytes.NewReader(e.ErrorData.Data))
			dec.UseNumber()
			if err := dec.Decode(&data); err == nil {
				payload["data"] = data
			} else {
				payload["data"] = string(e.ErrorData.Data)
			}
		}
		methods := make([]any, len(e.AuthMethods))
		for i := range e.AuthMethods {
			methods[i] = e.AuthMethods[i]
		}
		return FormatACPError(payload, methods)
	}
	data, _ := json.Marshal(e.ErrorData)
	return "ACP: " + string(data)
}

// RPCRequest 是一条请求或通知；通知的 ID 为空。
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// IsNotification 判断是否为通知（没有 id）。
func (r *RPCRequest) IsNotification() bool {
	return len(bytes.TrimSpace(r.ID)) == 0 || string(bytes.TrimSpace(r.ID)) == "null"
}

// RPCResponse 是一条响应。
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// NewRPCRequest 构造请求；params 为 nil 时省略字段。
func NewRPCRequest(id int64, method string, params any) (*RPCRequest, error) {
	raw, err := marshalParams(params)
	if err != nil {
		return nil, err
	}
	idRaw, err := json.Marshal(id)
	if err != nil {
		return nil, fmt.Errorf("序列化请求 ID 失败: %w", err)
	}
	return &RPCRequest{JSONRPC: JSONRPCVersion, ID: idRaw, Method: method, Params: raw}, nil
}

// NewRPCNotification 构造通知。
func NewRPCNotification(method string, params any) (*RPCRequest, error) {
	raw, err := marshalParams(params)
	if err != nil {
		return nil, err
	}
	return &RPCRequest{JSONRPC: JSONRPCVersion, Method: method, Params: raw}, nil
}

// NewRPCResponse 构造成功响应。
func NewRPCResponse(id json.RawMessage, result any) (*RPCResponse, error) {
	raw, err := marshalParams(result)
	if err != nil {
		return nil, err
	}
	return &RPCResponse{JSONRPC: JSONRPCVersion, ID: id, Result: raw}, nil
}

// NewRPCErrorResponse 构造错误响应。
func NewRPCErrorResponse(id json.RawMessage, code int, message string) *RPCResponse {
	return &RPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error:   &RPCError{Code: code, Message: message},
	}
}

func marshalParams(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("序列化 ACP 参数失败: %w", err)
	}
	return raw, nil
}

// ParseRPCMessage 解析一条帧；返回值中请求与响应至多一个非 nil。
//
// 对应 Python 版 _read() 中的 message.get("jsonrpc") / "method" / "id" 判断。
func ParseRPCMessage(data []byte) (*RPCRequest, *RPCResponse, error) {
	var probe struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Result  json.RawMessage `json:"result"`
		Error   *RPCError       `json:"error"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, nil, fmt.Errorf("ACP stdout 包含非协议输出: %w", err)
	}
	if probe.JSONRPC != JSONRPCVersion {
		return nil, nil, fmt.Errorf("ACP stdout 必须仅包含 JSON-RPC 2.0 消息，收到 %q", probe.JSONRPC)
	}
	if probe.Method != "" {
		var req RPCRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, nil, fmt.Errorf("解析 ACP 请求失败: %w", err)
		}
		return &req, nil, nil
	}
	var resp RPCResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, nil, fmt.Errorf("解析 ACP 响应失败: %w", err)
	}
	return nil, &resp, nil
}
