// Package runtime 传输层：长度前缀帧的读写。
//
// 对应 Python 版 src/plugin_runtime/transport/base.py：
// 分帧协议为 4 字节大端长度前缀 + 负载；Go 版负载统一为 UTF-8 JSON 行。
package runtime

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// 帧常量，与 Python 版 transport/base.py 一致。
const (
	// FrameHeaderSize 是 4 字节长度前缀的大小。
	FrameHeaderSize = 4
	// MaxFrameSize 是单帧负载上限（16 MiB）。
	MaxFrameSize = 16 * 1024 * 1024
	// FrameWriteTimeout 是单帧写入的默认最长阻塞时间。
	//
	// 为什么需要它：底层流可能是无缓冲、同步的（例如 net.Pipe 或子进程管道）。
	// 如果对端只读了半个帧就停止读取（截断帧、发了个超大帧头就跑掉），
	// 写端会一直阻塞在 Write 上 —— 而这条写操作发生在 RPCConn.Call
	// 创建超时定时器**之前**，于是 Call 的超时根本救不了它：
	// 调用方所在的 goroutine 会被无限期挂住。
	//
	// 一个行为异常的插件就能这样把宿主的插件调用链永久卡死，
	// 因此写帧必须有上界：超时即报错，让调用方按失败处理。
	FrameWriteTimeout = 30 * time.Second
	// FrameReadTimeout 是单帧负载读取的最长等待时间。
	//
	// 只作用于「帧头已收齐、负载尚未收齐」这一段：帧头里声明了 N 字节，
	// 对端却迟迟发不完，这属于协议违例（截断帧），不能无限期占住接收循环。
	//
	// 注意：帧头的读取**不加**超时 —— 帧连接是长驻的，对端可能很久才发
	// 下一帧，把「等待下一帧」也设上超时会让空闲连接被误判为断开。
	FrameReadTimeout = 30 * time.Second
)

// ErrFrameTooLarge 表示帧长度超过单帧上限（MaxFrameSize）。
//
// 接收方在**读取负载之前**就会用它拒绝超长帧，因此不会为了一个
// 超大帧头把整个负载缓冲进内存。
var ErrFrameTooLarge = errors.New("帧大小超过最大限制")

// Conn 是全双工帧连接。
type Conn struct {
	rw      io.ReadWriteCloser
	writeMu sync.Mutex
	closed  bool
	closeMu sync.Mutex

	timeoutMu    sync.RWMutex
	writeTimeout time.Duration
	readTimeout  time.Duration
}

// NewConn 把任意读写流包装为帧连接。
func NewConn(rw io.ReadWriteCloser) *Conn {
	return &Conn{
		rw:           rw,
		writeTimeout: FrameWriteTimeout,
		readTimeout:  FrameReadTimeout,
	}
}

// SetTimeouts 设置写入与读取超时。
//
// 传 0 表示沿用默认值（FrameWriteTimeout / FrameReadTimeout，均为 30s）。
//
// 之所以做成可配置：默认超时是「宁可失败、不可永久挂死」的取舍 ——
// 插件通道是本地的（进程内 / 管道），正常情况下 30s 绰绰有余；
// 而一个卡住不读的插件如果让它无限挂着，宿主就多一条永久卡死的协程。
// 测试需要把「对端不读」这个场景在可控的短时间内复现出来，所以做成可调。
//
// **生效前提**：只有底层流真正支持截止时间时，超时才生效。
// 底层不支持 deadline 时（Windows 上子进程的 stdin/stdout 管道是
// os.Pipe 出来的 *os.File，SetWriteDeadline/SetReadDeadline 会返回
// os.ErrNoDeadline），本项**不生效** —— 那种通道会退化为无超时。
// 这是操作系统限制，不是配置问题：调用 SetTimeouts 不会报错，
// 但也不能据此认为超时已经生效。
func (c *Conn) SetTimeouts(write, read time.Duration) {
	c.timeoutMu.Lock()
	defer c.timeoutMu.Unlock()
	if write > 0 {
		c.writeTimeout = write
	}
	if read > 0 {
		c.readTimeout = read
	}
}

// timeouts 读取当前的超时配置。
func (c *Conn) timeouts() (write, read time.Duration) {
	c.timeoutMu.RLock()
	defer c.timeoutMu.RUnlock()
	return c.writeTimeout, c.readTimeout
}

// SendFrame 发送一帧数据（4 字节长度前缀 + 负载）。
func (c *Conn) SendFrame(data []byte) error {
	if len(data) > MaxFrameSize {
		return fmt.Errorf("帧大小 %d 超过最大限制 %d: %w", len(data), MaxFrameSize, ErrFrameTooLarge)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	header := make([]byte, FrameHeaderSize)
	binary.BigEndian.PutUint32(header, uint32(len(data)))
	// 给写操作加上截止时间，避免对端不读时永久阻塞（见 FrameWriteTimeout）。
	writeTimeout, _ := c.timeouts()
	restore, err := c.setWriteDeadline(time.Now().Add(writeTimeout))
	if err != nil {
		return fmt.Errorf("设置写入超时失败: %w", err)
	}
	defer restore()
	if _, err := c.rw.Write(header); err != nil {
		return fmt.Errorf("写入帧头失败: %w", err)
	}
	if _, err := c.rw.Write(data); err != nil {
		return fmt.Errorf("写入帧负载失败: %w", err)
	}
	if f, ok := c.rw.(*os.File); ok {
		_ = f.Sync()
	}
	return nil
}

// setWriteDeadline 为底层流设置写截止时间，返回一个还原函数。
//
// 并非所有 io.ReadWriteCloser 都支持截止时间：
//   - 子进程的 stdin/stdout 管道在 Windows 上是 os.Pipe 出来的 *os.File，
//     SetWriteDeadline 会返回 os.ErrNoDeadline（"file type does not support deadline"）；
//   - stdioRW 包装的 os.Stdin/os.Stdout 同样可能不支持。
//
// 这些情况**不是错误**：该流就是没有超时能力，退化成无超时即可，
// 由调用方自己的超时兜底。如果把 os.ErrNoDeadline 当成错误抛出，
// 反而会让真实的子进程通道彻底不可用。
func (c *Conn) setWriteDeadline(deadline time.Time) (restore func(), err error) {
	switch conn := c.rw.(type) {
	case interface{ SetWriteDeadline(time.Time) error }:
		if err := conn.SetWriteDeadline(deadline); err != nil {
			if errors.Is(err, os.ErrNoDeadline) {
				// 该流不支持截止时间：静默降级为无超时。
				return func() {}, nil
			}
			return func() {}, fmt.Errorf("设置写截止时间失败: %w", err)
		}
		return func() { _ = conn.SetWriteDeadline(time.Time{}) }, nil
	default:
		return func() {}, nil
	}
}

// setReadDeadline 为底层流设置读截止时间，返回一个还原函数。
//
// 与 setWriteDeadline 同理：不支持截止时间的流退化为无超时
// （含 Windows 上 os.Pipe 返回 os.ErrNoDeadline 的情况）。
func (c *Conn) setReadDeadline(deadline time.Time) (restore func(), err error) {
	switch conn := c.rw.(type) {
	case interface{ SetReadDeadline(time.Time) error }:
		if err := conn.SetReadDeadline(deadline); err != nil {
			if errors.Is(err, os.ErrNoDeadline) {
				return func() {}, nil
			}
			return func() {}, fmt.Errorf("设置读截止时间失败: %w", err)
		}
		return func() { _ = conn.SetReadDeadline(time.Time{}) }, nil
	default:
		return func() {}, nil
	}
}

// RecvFrame 接收一帧数据；连接对端关闭时返回 io.EOF（或 io.ErrUnexpectedEOF）。
func (c *Conn) RecvFrame() ([]byte, error) {
	header := make([]byte, FrameHeaderSize)
	if _, err := io.ReadFull(c.rw, header); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(header)
	if length > MaxFrameSize {
		// 在分配/读取负载**之前**就拒绝：超长帧头不应导致把整个负载
		// 缓冲进内存（那正是这一层要防的内存放大攻击）。
		return nil, fmt.Errorf("帧大小 %d 超过最大限制 %d: %w", length, MaxFrameSize, ErrFrameTooLarge)
	}
	// 负载读取加超时：帧头声明了 N 字节但对端发不完（截断帧）时，
	// 接收循环不能被无限期占住。
	_, readTimeout := c.timeouts()
	restore, err := c.setReadDeadline(time.Now().Add(readTimeout))
	if err != nil {
		return nil, fmt.Errorf("设置读取超时失败: %w", err)
	}
	defer restore()
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.rw, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// Close 关闭连接；幂等。
func (c *Conn) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.rw.Close()
}

// IsClosed 返回连接是否已关闭。
func (c *Conn) IsClosed() bool {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	return c.closed
}

// StdioConn 返回承载在 stdin/stdout 上的帧连接（Runner 子进程侧使用）。
func StdioConn() *Conn {
	return NewConn(&stdioRW{in: os.Stdin, out: os.Stdout})
}

type stdioRW struct {
	in  io.Reader
	out io.Writer
}

func (s *stdioRW) Read(p []byte) (int, error)  { return s.in.Read(p) }
func (s *stdioRW) Write(p []byte) (int, error) { return s.out.Write(p) }
func (s *stdioRW) Close() error                { return nil }

// DialTCP 建立到 Host 的 TCP 帧连接（Runner 侧使用）。
func DialTCP(address string) (*Conn, error) {
	conn, err := net.Dial("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("连接 Host 失败: %w", err)
	}
	return NewConn(conn), nil
}

// flushWriter 供需要缓冲输出的场景使用；stdio 直接写入即可保证帧完整。
var _ = bufio.NewReader
