package runtime

import (
	"io"
	"time"
)

// pipeRW 把独立的读/写管道组合为 io.ReadWriteCloser。
// 子进程的 stdout 作为读端、stdin 作为写端，对应 Python 版
// transport/named_pipe.py 的分帧读取与写入分离。
type pipeRW struct {
	reader io.Reader
	writer io.Writer
}

// Read 从读端读取。
func (p *pipeRW) Read(b []byte) (int, error) { return p.reader.Read(b) }

// Write 向写端写入。
func (p *pipeRW) Write(b []byte) (int, error) { return p.writer.Write(b) }

// Close 关闭写端（若可关闭）。
func (p *pipeRW) Close() error {
	if c, ok := p.writer.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// SetReadDeadline 透传读端截止时间（若底层支持）。
//
// 子进程 stdout 来自 cmd.StdoutPipe()，是 *os.File，支持 SetReadDeadline；
// 透传之后，传输层的「截断帧读超时」才能真正生效（见 transport.go
// 的 FrameReadTimeout）。底层不支持时静默忽略：读写行为退化为无超时。
func (p *pipeRW) SetReadDeadline(t time.Time) error {
	if c, ok := p.reader.(interface{ SetReadDeadline(time.Time) error }); ok {
		return c.SetReadDeadline(t)
	}
	return nil
}

// SetWriteDeadline 透传写端截止时间（若底层支持）。
//
// 同 SetReadDeadline：子进程 stdin 是 *os.File，支持 SetWriteDeadline，
// 因此传输层的写超时（见 FrameWriteTimeout）在真实的子进程通道上同样有效。
func (p *pipeRW) SetWriteDeadline(t time.Time) error {
	if c, ok := p.writer.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return c.SetWriteDeadline(t)
	}
	return nil
}
