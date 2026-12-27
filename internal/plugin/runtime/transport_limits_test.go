// 传输层的边界条件测试：超大帧与畸形帧。
//
// 覆盖两条防线：
//  1. 单帧负载上限（MaxFrameSize，16 MiB）—— 超长帧必须在**读取负载之前**
//     被拒绝，否则一个帧头就能让宿主分配/缓冲任意大小的内存。
//  2. 畸形 / 截断帧 —— 协议违例不能让传输层不可用：
//     要么这一帧被跳过、后续请求照常工作，要么连接被干净地判为不可用
//     并带着**真实原因**立刻失败（而不是让调用方干等一个超时）。
//
// 这些测试都必须在有限时间内结束：任何一处阻塞都用带超时的 select 兜底，
// 绝不让测试自身把整个包的测试挂住。
package runtime

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeRawFrame 写出一帧原始字节（4 字节大端长度前缀 + 负载）。
func writeRawFrame(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	header := make([]byte, FrameHeaderSize)
	binary.BigEndian.PutUint32(header, uint32(len(payload)))
	// net.Pipe 是同步的：写阻塞时读方必须同时在读，否则会卡住。
	go func() {
		_, _ = conn.Write(header)
		_, _ = conn.Write(payload)
	}()
}

// TestRPCTransportRejectsOversizedFrame 验证超过单帧上限的帧被明确拒绝。
//
// 三层断言：
//  1. **发送端**：SendFrame 直接拒绝超长负载，错误里带上具体上限值。
//  2. **接收端**：帧头声明超长时，RecvFrame 在读取负载**之前**就报错 ——
//     错误信息里必须出现上限值（MaxFrameSize），这样运维才知道撞的是哪条线；
//     而且用 errors.Is 命中 ErrFrameTooLarge，便于调用方分类处理。
//  3. **不缓冲整帧**：接收端声明一个远超上限的长度后，对端**只发帧头不发负载**；
//     RecvFrame 必须立刻返回错误（而不是等着把负载读完）。
//     如果实现是「先分配 length 大小的缓冲再校验」，这一步就会挂住 ——
//     所以用带超时的 select 兜底，超时就直接 t.Fatal。
func TestRPCTransportRejectsOversizedFrame(t *testing.T) {
	// ---- 第 1 层：发送端拒绝 ----
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	sender := NewConn(client)
	receiver := NewConn(server)

	err := sender.SendFrame(make([]byte, MaxFrameSize+1))
	require.Error(t, err, "超过上限的帧必须被拒绝")
	assert.ErrorIs(t, err, ErrFrameTooLarge, "应当能用 errors.Is 识别超限错误")
	// 错误信息里必须提到上限值 —— 这条要求正是「assert the error mentions the limit」。
	assert.Contains(t, err.Error(), "16777216", "错误信息应包含单帧上限值")
	assert.Contains(t, err.Error(), "超过最大限制", "错误信息应说明是超限")

	// ---- 第 2 层：接收端在读取负载之前就拒绝 ----
	// 对端声明一个超长的帧，但只发帧头。
	oversizedHeader := make([]byte, FrameHeaderSize)
	binary.BigEndian.PutUint32(oversizedHeader, uint32(MaxFrameSize+1))
	go func() { _, _ = client.Write(oversizedHeader) }()

	type recvResult struct {
		data []byte
		err  error
	}
	resultCh := make(chan recvResult, 1)
	go func() {
		data, err := receiver.RecvFrame()
		resultCh <- recvResult{data: data, err: err}
	}()

	select {
	case res := <-resultCh:
		require.Error(t, res.err, "超长帧必须报错")
		assert.Nil(t, res.data, "超长帧不应返回负载")
		assert.ErrorIs(t, res.err, ErrFrameTooLarge)
		assert.Contains(t, res.err.Error(), "16777216",
			"错误信息应包含单帧上限值")
		assert.Contains(t, res.err.Error(), "超过最大限制", "错误信息应说明是超限")
	case <-time.After(5 * time.Second):
		t.Fatal("RecvFrame 未能在有限时间内拒绝超长帧（疑似先把负载缓冲进内存）")
	}

	// ---- 第 3 层：绝不把整个负载缓冲进内存 ----
	//
	// 对端声明一个荒谬的长度（uint32 最大值 ≈ 4 GiB），却**一个负载字节都不发**。
	//
	// 如果实现是「先 make([]byte, length) 再校验上限」，这一步会试图分配
	// 4 GiB 内存（可能直接 OOM，或者分配成功但一直等负载读完）——
	// 两种情况都会让下面的 select 超时，测试以清晰的 t.Fatal 失败。
	//
	// 正确的实现必须在**分配之前**就根据帧头拒绝它。
	hugeHeader := make([]byte, FrameHeaderSize)
	binary.BigEndian.PutUint32(hugeHeader, ^uint32(0)) // 4294967295 字节 ≈ 4 GiB
	go func() { _, _ = client.Write(hugeHeader) }()

	hugeCh := make(chan recvResult, 1)
	go func() {
		data, err := receiver.RecvFrame()
		hugeCh <- recvResult{data: data, err: err}
	}()

	select {
	case res := <-hugeCh:
		require.Error(t, res.err, "声明 4 GiB 的帧必须被拒绝")
		assert.Nil(t, res.data, "不应返回任何负载")
		assert.ErrorIs(t, res.err, ErrFrameTooLarge)
		assert.Contains(t, res.err.Error(), "16777216",
			"错误信息应包含单帧上限值")
	case <-time.After(5 * time.Second):
		t.Fatal("RecvFrame 未能在有限时间内拒绝超大帧头（疑似先把整个负载缓冲进内存）")
	}
}

// TestRPCTransportSurvivesMalformedFrame 验证畸形帧不会让传输层不可用。
//
// 两个子场景：
//
//		A. **负载畸形但帧结构完好**：帧头长度正确、负载是坏掉的 JSON。
//		   这属于「一帧坏了」而不是「连接坏了」——接收循环应当跳过这一帧，
//		   后续请求照常工作。（与 Python 版 _recv_loop 的处理一致：
//		   解码失败只记日志并 continue。）
//
//		B. **帧被截断**：帧头声明 N 字节，对端只发了 N/2。
//		   这时接收方会一直等剩下的字节。对端既然已经把帧写坏了，
//	  传输层就不能无限期占着接收循环，也不能让下一次调用挂死。
//
//		两种情形都用「带超时的 select」驱动：任何一步超过时限就 t.Fatal，
//		绝不会让测试把整个包挂住。
func TestRPCTransportSurvivesMalformedFrame(t *testing.T) {
	// ================= 子场景 A：负载畸形，帧结构完好 =================
	t.Run("畸形负载后仍可正常调用", func(t *testing.T) {
		hostSide, peerSide := net.Pipe()
		host := NewRPCConn(NewConn(hostSide), "host")
		host.Start()
		defer host.Close()
		defer func() { _ = peerSide.Close() }()

		// 对端：先发一帧坏 JSON，再正常应答后续请求。
		go func() {
			peer := NewConn(peerSide)
			bad := []byte(`{"protocol_version":"1.0.0","message_type":"request",`)
			writeRawFrame(t, peerSide, bad)

			// 读取宿主的请求并回一个合法响应。
			data, err := peer.RecvFrame()
			if err != nil {
				return
			}
			req, err := DecodeEnvelope(data)
			if err != nil {
				return
			}
			raw, err := EncodeEnvelope(req.MakeResponse(map[string]any{"ok": true}, nil))
			if err != nil {
				return
			}
			_ = peer.SendFrame(raw)
		}()

		ctx := context.Background()
		resp, err := callWithDeadline(t, host, ctx, "plugin.ping", "p", nil, 5*time.Second)
		require.NoError(t, err, "畸形帧之后，下一次合法调用必须成功")
		require.NotNil(t, resp)
		assert.Equal(t, true, resp.Payload["ok"])
	})

	// ================= 子场景 B：帧被截断 =================
	t.Run("截断帧后不会挂死", func(t *testing.T) {
		hostSide, peerSide := net.Pipe()
		hostConn := NewConn(hostSide)
		// 把读写超时调到很短，让「对端不读 / 帧发不齐」这个场景
		// 在可控的短时间内复现，而不是等默认的 30s。
		hostConn.SetTimeouts(2*time.Second, 2*time.Second)
		host := NewRPCConn(hostConn, "host")
		host.Start()
		defer host.Close()
		defer func() { _ = peerSide.Close() }()

		// 对端声明 100 字节的帧，却只发 10 字节 —— 帧永远收不齐。
		truncatedHeader := make([]byte, FrameHeaderSize)
		binary.BigEndian.PutUint32(truncatedHeader, 100)
		go func() {
			_, _ = peerSide.Write(truncatedHeader)
			_, _ = peerSide.Write([]byte("0123456789"))
		}()

		// 接收方会卡在等剩下的 90 字节上。此时宿主的下一次调用
		// 既可能因为写不出去而挂死，也可能因为对端不读而一直等响应。
		//
		// 关键断言：**必须在有限时间内返回**，不能无限期挂住调用方。
		// 这正是之前真实存在的缺陷：写帧发生在 Call 的超时定时器创建之前，
		// 对端不读时调用方会被永久挂住，而 Call 的超时根本救不了它。
		start := time.Now()
		_, err := callWithDeadline(t, host, context.Background(),
			"plugin.ping", "p", nil, 8*time.Second)
		elapsed := time.Since(start)

		if err == nil {
			// 对端最终把帧补齐并正常应答了，也算通过（传输层没坏）。
			t.Logf("截断帧后调用仍然成功（耗时 %v）", elapsed)
		} else {
			// 失败了也必须失败得干脆：带上真实原因，而不是干等超时。
			t.Logf("截断帧后调用失败（耗时 %v）: %v", elapsed, err)
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) {
				assert.NotEqual(t, CodeTimeout, rpcErr.Code,
					"传输层已知连接不可用时不应报超时（真实原因应被带出来）")
			}
		}
		assert.Less(t, elapsed, 8*time.Second, "调用必须及时返回，不能无限期挂死")
	})
}

// callWithDeadline 调用 RPCConn.Call，并用超时兜底避免测试自身挂死。
//
// Call 内部已经有超时，但 Call 的**发送**阶段发生在定时器创建之前，
// 因此这里额外加一层外层保护：万一哪一步又出现无界阻塞，
// 测试会 t.Fatal 而不是把整个包的测试拖到超时。
func callWithDeadline(t *testing.T, c *RPCConn, ctx context.Context,
	method, pluginID string, payload map[string]any, limit time.Duration) (*Envelope, error) {
	t.Helper()
	type callResult struct {
		resp *Envelope
		err  error
	}
	ch := make(chan callResult, 1)
	go func() {
		resp, err := c.Call(ctx, method, pluginID, payload, int(limit/time.Millisecond))
		ch <- callResult{resp: resp, err: err}
	}()
	select {
	case res := <-ch:
		return res.resp, res.err
	case <-time.After(limit):
		t.Fatalf("RPC 调用在 %v 内没有返回（疑似无限期阻塞）", limit)
		return nil, nil
	}
}
