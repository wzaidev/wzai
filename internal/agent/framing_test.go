// 本文件覆盖 JSON-RPC 消息模型与 NDJSON 分帧。
package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestEncodeFrame 追加换行。
func TestEncodeFrame(t *testing.T) {
	data, err := EncodeFrame(map[string]any{"jsonrpc": "2.0", "method": "ping"})
	require.NoError(t, err)
	require.True(t, bytes.HasSuffix(data, []byte("\n")))
	require.Equal(t, `{"jsonrpc":"2.0","method":"ping"}`+"\n", string(data))
}

// TestFrameReaderHandlesPartialReads 验证传输层按任意大小拆分数据都能拼出完整帧。
func TestFrameReaderHandlesPartialReads(t *testing.T) {
	payload := `{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n" +
		`{"jsonrpc":"2.0","method":"session/update","params":{}}` + "\n"
	// 每次只给出 1 字节，模拟最极端的拆包。
	reader := NewFrameReader(&byteReader{data: []byte(payload), chunk: 1})
	first, err := reader.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, string(first))

	second, err := reader.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"jsonrpc":"2.0","method":"session/update","params":{}}`, string(second))

	_, err = reader.ReadMessage()
	require.ErrorIs(t, err, io.EOF)
}

// TestFrameReaderSplitsAcrossWrites 验证 split line（两条消息共用一次 Read）。
func TestFrameReaderSplitsAcrossWrites(t *testing.T) {
	payload := []byte(`{"a":1}` + "\n" + `{"b":2}` + "\n" + `{"c":3}` + "\n")
	reader := NewFrameReader(&byteReader{data: payload, chunk: len(payload)}) // 一次全给
	for _, want := range []string{`{"a":1}`, `{"b":2}`, `{"c":3}`} {
		line, err := reader.ReadMessage()
		require.NoError(t, err)
		require.JSONEq(t, want, string(line))
	}
}

// TestFrameReaderSkipsBlankLines 验证空行被跳过。
func TestFrameReaderSkipsBlankLines(t *testing.T) {
	payload := []byte("\n\r\n" + `{"ok":true}` + "\n\n")
	reader := NewFrameReader(&byteReader{data: payload, chunk: 3})
	line, err := reader.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"ok":true}`, string(line))
}

// TestFrameReaderRejectsOversizedFrame 验证超长帧被拒绝。
func TestFrameReaderRejectsOversizedFrame(t *testing.T) {
	reader := NewFrameReader(bytes.NewReader(bytes.Repeat([]byte("a"), 1024)))
	reader.max = 16
	_, err := reader.ReadMessage()
	require.ErrorIs(t, err, ErrFrameTooLarge)
}

// TestFrameReaderEOFTrailingData 验证没有换行的末尾内容按 Python readline 语义
// 仍作为一帧返回，下一次读取才得到 EOF。
func TestFrameReaderEOFTrailingData(t *testing.T) {
	reader := NewFrameReader(&byteReader{data: []byte(`{"x":1}`), chunk: 2})
	line, err := reader.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"x":1}`, string(line))
	_, err = reader.ReadMessage()
	require.ErrorIs(t, err, io.EOF)
}

// TestParseRPCMessageVariants 验证请求/通知/响应解析。
func TestParseRPCMessageVariants(t *testing.T) {
	req, resp, err := ParseRPCMessage([]byte(`{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"sessionId":"s"}}`))
	require.NoError(t, err)
	require.NotNil(t, req)
	require.Nil(t, resp)
	require.False(t, req.IsNotification())

	req, resp, err = ParseRPCMessage([]byte(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}}`))
	require.NoError(t, err)
	require.NotNil(t, req)
	require.Nil(t, resp)
	require.True(t, req.IsNotification())

	req, resp, err = ParseRPCMessage([]byte(`{"jsonrpc":"2.0","id":7,"result":{"stopReason":"end_turn"}}`))
	require.NoError(t, err)
	require.Nil(t, req)
	require.NotNil(t, resp)
	require.Nil(t, resp.Error)

	_, _, err = ParseRPCMessage([]byte(`{"jsonrpc":"1.0","id":1,"method":"x"}`))
	require.Error(t, err)

	_, _, err = ParseRPCMessage([]byte(`not json`))
	require.Error(t, err)
}

// TestRequestErrorFormat 验证 ACPRequestError 的消息格式。
func TestRequestErrorFormat(t *testing.T) {
	raw := RPCError{Code: -32601, Message: "方法不存在"}
	err := &ACPRequestError{ErrorData: raw}
	require.EqualError(t, err, `ACP: {"code":-32601,"message":"方法不存在"}`)
}

// TestRPCRequestIDEncoding 验证请求 ID 的编码与解析。
func TestRPCRequestIDEncoding(t *testing.T) {
	req, err := NewRPCRequest(42, "initialize", map[string]any{"protocolVersion": 1})
	require.NoError(t, err)
	data, err := json.Marshal(req)
	require.NoError(t, err)
	parsedReq, parsedResp, err := ParseRPCMessage(data)
	require.NoError(t, err)
	require.NotNil(t, parsedReq)
	require.Nil(t, parsedResp)
	var id int64
	require.NoError(t, json.Unmarshal(parsedReq.ID, &id))
	require.EqualValues(t, 42, id)
}

// byteReader 按固定块大小读取，模拟底层流拆包。
type byteReader struct {
	data  []byte
	chunk int
	pos   int
}

func (r *byteReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := r.chunk
	if len(p) < n {
		n = len(p)
	}
	if remaining := len(r.data) - r.pos; n > remaining {
		n = remaining
	}
	copy(p, r.data[r.pos:r.pos+n])
	r.pos += n
	return n, nil
}
