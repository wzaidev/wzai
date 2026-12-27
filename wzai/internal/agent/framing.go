// 本文件对应 Python 版 acp.py 中的 NDJSON 分帧行为。
//
// ACP 使用 JSON-RPC 2.0，消息之间以换行符分隔（newline-delimited JSON）。
// Python 的 StreamReader.readline() 会处理半包与拆行；Go 版用 bufio.Reader
// 累积到换行为止，因此同样支持“一次 Read 只拿到半个 JSON”的传输实现。

package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// defaultMaxFrameBytes 与 Python 版 create_subprocess_exec(limit=64 MiB) 对齐。
const defaultMaxFrameBytes = 64 * 1024 * 1024

// ErrFrameTooLarge 表示单行 JSON 超过上限。
var ErrFrameTooLarge = errors.New("ACP 单条消息超过大小上限")

// FrameReader 从字节流读取换行分隔的 JSON 帧。
type FrameReader struct {
	reader *bufio.Reader
	max    int
}

// NewFrameReader 创建帧读取器。
func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{reader: bufio.NewReaderSize(r, 64*1024), max: defaultMaxFrameBytes}
}

// ReadMessage 读取一条完整帧，自动去掉行尾的 \n 或 \r\n，并跳过空行。
//
// 与 Python 的 readline() 一致：传输层可以任意拆分数据块，这里只在遇到
// 换行后才返回，因此不会把半条 JSON 交给上层解析。
//
// 单帧大小受 max 限制：读取过程中即累计长度，超限立即返回 ErrFrameTooLarge，
// 不会像 bufio.ReadBytes 那样先为超长行分配完整内存。
func (f *FrameReader) ReadMessage() ([]byte, error) {
	var buf []byte
	for {
		chunk, err := f.reader.ReadSlice('\n')
		if len(chunk) > 0 {
			if len(buf)+len(chunk) > f.max {
				// 丢弃本行剩余数据，避免超长帧的残留污染下一帧解析。
				if !bytes.HasSuffix(chunk, []byte("\n")) {
					f.discardLine()
				}
				return nil, ErrFrameTooLarge
			}
			buf = append(buf, chunk...)
		}
		if err == nil {
			trimmed := bytes.TrimRight(buf, "\r\n")
			if len(bytes.TrimSpace(trimmed)) == 0 {
				// 跳过空行。
				buf = buf[:0]
				continue
			}
			return trimmed, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			// 缓冲区已满但还没遇到换行，继续累积。
			continue
		}
		trimmed := bytes.TrimRight(buf, "\r\n")
		if len(bytes.TrimSpace(trimmed)) > 0 {
			// 即使同时返回了 io.EOF，也先把已读到的完整帧交给调用方。
			return trimmed, nil
		}
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, err
	}
}

// discardLine 丢弃当前行剩余数据（直到换行或流结束）。
func (f *FrameReader) discardLine() {
	for {
		_, err := f.reader.ReadSlice('\n')
		if err == nil {
			return
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return
	}
}

// ReadJSON 读取一条帧并反序列化。
func (f *FrameReader) ReadJSON(v any) error {
	data, err := f.ReadMessage()
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("解析 ACP JSON 帧失败: %w", err)
	}
	return nil
}

// FrameWriter 把对象写成换行分隔的 JSON 帧，内部串行化并发写入。
type FrameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// NewFrameWriter 创建帧写入器。
func NewFrameWriter(w io.Writer) *FrameWriter {
	return &FrameWriter{w: w}
}

// WriteMessage 序列化并写入一条帧（含换行）。
func (f *FrameWriter) WriteMessage(v any) error {
	data, err := EncodeFrame(v)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	_, err = f.w.Write(data)
	return err
}

// EncodeFrame 把对象编码成以换行结尾的 JSON 字节。
func EncodeFrame(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("序列化 ACP 消息失败: %w", err)
	}
	return append(data, '\n'), nil
}
