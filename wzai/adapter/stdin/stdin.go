// Package adapterstdin provides a minimal console adapter (mioku adapter-stdin
// port). It is the debugging surface: type a line, see the bot's reply.
package adapterstdin

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wzai/wzai/core"
)

// 读循环相关常量。
const (
	// defaultMaxLineBytes 是单行输入的默认上限（4 MiB）。
	// 超过上限的行会被整行丢弃，保证内存占用有界：
	// 一行超长输入不应该把整个进程拖垮，也不应该被当成 EOF。
	defaultMaxLineBytes = 4 * 1024 * 1024
	// readBufferSize 是内部缓冲大小（64 KiB）。
	readBufferSize = 64 * 1024
)

// InstanceConfig mirrors mioku-adapter-stdin.
type InstanceConfig struct {
	// Nickname is shown as the bot's display name.
	Nickname string `json:"nickname"`
	// Prompt is printed before reading each line ("" disables the prompt).
	Prompt string `json:"prompt"`
	// ExitOnEOF stops the whole bot when stdin closes (default true). This
	// also makes `bot < script.txt` terminate instead of hanging.
	ExitOnEOF *bool `json:"exit_on_eof"`
	// SelfID overrides the synthetic console account id.
	SelfID string `json:"self_id"`
}

func init() {
	core.RegisterAdapter(core.AdapterDefinition{
		Name:       "stdin",
		Version:    "1.1.0",
		APIVersion: 1,
		Schema: &core.AdapterSchema{
			InstanceDefault: map[string]any{
				"nickname":    "console",
				"prompt":      "",
				"exit_on_eof": true,
			},
			InstanceFields: []core.AdapterField{
				{Key: "nickname", Label: "昵称", Type: "text", Default: "console"},
				{Key: "prompt", Label: "输入提示符", Type: "text", Description: "留空则不打印提示符"},
				{Key: "exit_on_eof", Label: "stdin 结束时退出", Type: "switch", Default: true,
					Description: "关闭后进程会继续运行（适合后台常驻 + 无交互）"},
				{Key: "self_id", Label: "自身 ID", Type: "text", Description: "默认 stdin"},
			},
		},
		Create: func(ctx core.AdapterCreateContext) (core.Adapter, error) {
			cfg := InstanceConfig{Nickname: "console", SelfID: "stdin"}
			if v, ok := ctx.Config["nickname"].(string); ok && v != "" {
				cfg.Nickname = v
			}
			if v, ok := ctx.Config["prompt"].(string); ok {
				cfg.Prompt = v
			}
			if v, ok := ctx.Config["self_id"].(string); ok && v != "" {
				cfg.SelfID = v
			}
			cfg.ExitOnEOF = boolPtr(true)
			if v, ok := ctx.Config["exit_on_eof"].(bool); ok {
				cfg.ExitOnEOF = boolPtr(v)
			}
			return &stdinAdapter{
				cfg:          cfg,
				logger:       ctx.Logger,
				in:           os.Stdin,
				maxLineBytes: defaultMaxLineBytes,
			}, nil
		},
	})
}

func boolPtr(v bool) *bool { return &v }

// exitOnEOF reports the effective setting (default true).
func (c InstanceConfig) exitOnEOF() bool {
	return c.ExitOnEOF == nil || *c.ExitOnEOF
}

type stdinAdapter struct {
	cfg    InstanceConfig
	logger *slog.Logger
	in     io.Reader
	// maxLineBytes 是单行输入上限；<=0 时使用 defaultMaxLineBytes。
	maxLineBytes int

	mu      sync.Mutex
	running bool
	stopCh  chan struct{}
}

func (a *stdinAdapter) Name() string { return "stdin" }

// nowUnixSeconds 返回当前 Unix 秒级时间戳。
//
// core.Event.Time 在全仓库统一使用「秒」（OneBot 事件时间、plugin/human 的
// time.Unix(e.Time, 0) 都是秒级），这里不要再误用毫秒。
func nowUnixSeconds() int64 { return time.Now().Unix() }

// log 返回可用的日志器；ctx.Logger 可能为空，回退到默认 logger，
// 避免在读错误路径上因为 nil 解引用把整个进程带崩。
func (a *stdinAdapter) log() *slog.Logger {
	if a.logger != nil {
		return a.logger
	}
	return slog.Default()
}

// selfID 返回操作员身份 ID；未配置时回退到 "stdin"。
func (a *stdinAdapter) selfID() string {
	if id := strings.TrimSpace(a.cfg.SelfID); id != "" {
		return id
	}
	return "stdin"
}

// lineLimit 返回生效的单行上限。
func (a *stdinAdapter) lineLimit() int {
	if a.maxLineBytes > 0 {
		return a.maxLineBytes
	}
	return defaultMaxLineBytes
}

// readResult 是读循环向派发循环交付的一条结果。
type readResult struct {
	line    string
	tooLong bool
	err     error
}

func (a *stdinAdapter) Start(actx *core.AdapterContext) error {
	if actx == nil {
		return errors.New("stdin 适配器缺少运行时上下文")
	}
	// The console shares its identity with the operator; never suppress by id.
	actx.SetSuppressSelf(false)

	a.mu.Lock()
	if a.running {
		a.mu.Unlock()
		return errors.New("stdin 适配器已在运行")
	}
	stopCh := make(chan struct{})
	a.stopCh = stopCh
	a.running = true
	a.mu.Unlock()

	selfID := a.selfID()
	bot := &core.Bot{
		ID:       selfID,
		Adapter:  "stdin",
		Nickname: a.cfg.Nickname,
		Online:   true,
		SendMessage: func(target core.MessageTarget, m *core.Message) (*core.SentMessage, error) {
			prefix := "bot>"
			if target.Type == "group" && target.GroupID != "" {
				prefix = "bot[group:" + target.GroupID + "]>"
			}
			fmt.Println(prefix, m.String())
			return &core.SentMessage{}, nil
		},
		SendAPI: func(action string, params map[string]any, out any) error {
			return fmt.Errorf("stdin adapter does not support API %q", action)
		},
	}
	unreg := actx.RegisterBot(bot)

	// 配置操作员身份（管理员可执行写入类 human 命令）。
	// stdin 适配器的用户 ID 是 self_id（默认 "stdin"），把它登记为管理员，
	// 使控制台用户天然具备 human 命令的完整权限。
	if actx.Runtime() != nil && actx.Runtime().AddAdmin != nil {
		actx.Runtime().AddAdmin(selfID)
	}

	results := make(chan readResult)
	// 读协程与派发协程分离：
	// 读协程负责阻塞在底层 Read 上，派发协程负责在 Stop 时立即退出，
	// 避免 Stop 之后仍派发事件。
	go a.readLoop(stopCh, results)
	go a.dispatchLoop(actx, bot, stopCh, results, unreg)
	return nil
}

// readLoop 持续从输入读取行，直到 EOF/读错误或适配器被停止。
func (a *stdinAdapter) readLoop(stopCh chan struct{}, out chan<- readResult) {
	defer close(out)
	br := bufio.NewReaderSize(a.in, readBufferSize)
	for {
		if a.cfg.Prompt != "" {
			fmt.Print(a.cfg.Prompt)
		}
		line, tooLong, err := readLimitedLine(br, a.lineLimit())
		res := readResult{line: string(line), tooLong: tooLong, err: err}
		select {
		case out <- res:
		case <-stopCh:
			return
		}
		if err != nil {
			return
		}
	}
}

// dispatchLoop 消费读循环的结果并派发命令事件。
func (a *stdinAdapter) dispatchLoop(
	actx *core.AdapterContext,
	bot *core.Bot,
	stopCh chan struct{},
	results <-chan readResult,
	unreg func(),
) {
	defer unreg()
	for {
		select {
		case <-stopCh:
			return
		case res, ok := <-results:
			if !ok {
				return
			}
			// Stop 之后不再处理任何输入。
			select {
			case <-stopCh:
				return
			default:
			}
			if res.tooLong {
				a.log().Warn("stdin 输入行过长，已丢弃", "limit", a.lineLimit())
			} else if line := strings.TrimSpace(res.line); line != "" {
				a.handleLine(actx, bot, line)
			}
			if res.err != nil {
				a.handleEOF(actx, bot, stopCh, res.err)
				return
			}
		}
	}
}

// handleLine 把一行输入派发成命令事件。
//
// 单行处理里的 panic 会被捕获并记录：适配器是长驻组件，
// 一条畸形输入不应该让整个进程退出。
func (a *stdinAdapter) handleLine(actx *core.AdapterContext, bot *core.Bot, line string) {
	defer func() {
		if r := recover(); r != nil {
			a.log().Error("stdin 行处理 panic", "err", r)
		}
	}()
	msg := core.AsMessage(line)
	ev := &core.Event{
		Kind:        core.KindMessage,
		Type:        "message.private",
		Routes:      core.BuildRoutes("stdin", "message", "private"),
		Adapter:     "stdin",
		BotID:       bot.ID,
		Bot:         bot,
		Time:        nowUnixSeconds(),
		MessageType: "private",
		UserID:      a.selfID(),
		Sender:      core.SenderInfo{UserID: a.selfID(), Nickname: a.cfg.Nickname},
		RawMessage:  line,
		Message:     msg,
	}
	actx.Dispatch(ev)
}

// handleEOF 处理输入流结束的情况。
//
// 已经被显式 Stop 的适配器不再上报断开、也不再请求整机退出。
func (a *stdinAdapter) handleEOF(actx *core.AdapterContext, bot *core.Bot, stopCh chan struct{}, cause error) {
	select {
	case <-stopCh:
		return
	default:
	}
	a.mu.Lock()
	a.running = false
	a.mu.Unlock()

	if cause != nil && !errors.Is(cause, io.EOF) {
		a.log().Warn("stdin 读取失败", "err", cause)
	}
	actx.EmitBotDisconnected(bot, "stdin closed")
	if a.cfg.exitOnEOF() {
		// Nothing left to read: drop the console bot so the
		// embedder's shutdown path runs instead of hanging.
		actx.StopSelf("stdin closed")
	}
}

// Stop 停止适配器。可重复调用，语义幂等。
func (a *stdinAdapter) Stop(reason string) error {
	a.mu.Lock()
	if !a.running {
		a.mu.Unlock()
		return nil
	}
	a.running = false
	stopCh := a.stopCh
	a.stopCh = nil
	a.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	// 关闭底层输入（若可关闭），让阻塞在 Read 上的读协程立刻退出，
	// 避免 Stop 之后还留下一个永远醒不过来的协程。
	a.closeInput()
	return nil
}

// closeInput 关闭底层输入以中断阻塞中的读取。
//
// os.Stdin 属于进程级资源，这里不关闭：同进程内可能还有其他消费者，
// 关闭后适配器也无法再次启动。
func (a *stdinAdapter) closeInput() {
	c, ok := a.in.(io.Closer)
	if !ok {
		return
	}
	if f, isFile := a.in.(*os.File); isFile && f == os.Stdin {
		return
	}
	_ = c.Close()
}

// Instances reports the single console bot.
func (a *stdinAdapter) Instances() []core.AdapterInstanceInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	return []core.AdapterInstanceInfo{{
		Name: "console", BotID: a.selfID(), Nickname: a.cfg.Nickname,
		Protocol: "stdin", Online: a.running,
	}}
}

// readLimitedLine 读取一行（不含行尾换行符）。
//
// 返回值：
//   - line：行内容（超长时为空）；
//   - tooLong：行长度超过 limit，超出的内容已被丢弃；
//   - err：非 nil 表示输入流结束或出错。其中 err == io.EOF 时 line 仍可能
//     携带最后一行「没有换行符结尾」的内容。
//
// 内存占用被 limit 限制：超长行只保留 limit 字节，其余部分边读边丢。
func readLimitedLine(br *bufio.Reader, limit int) (line []byte, tooLong bool, err error) {
	if limit <= 0 {
		limit = defaultMaxLineBytes
	}
	var buf []byte
	over := false
	for {
		chunk, rerr := br.ReadSlice('\n')
		if len(chunk) > 0 {
			switch {
			case over:
				// 超出上限的部分直接丢弃，不再累积。
			case len(buf)+len(chunk) > limit:
				over = true
				buf = buf[:0]
			default:
				buf = append(buf, chunk...)
			}
		}
		switch rerr {
		case nil:
			return trimEOL(buf), over, nil
		case bufio.ErrBufferFull:
			// 缓冲区满但还没读到换行符：继续读，超过上限就丢弃。
			continue
		default:
			if len(buf) == 0 && !over {
				return nil, false, rerr
			}
			return trimEOL(buf), over, rerr
		}
	}
}

// trimEOL 去掉行尾的 \r\n / \n。
func trimEOL(b []byte) []byte {
	b = bytesTrimSuffix(b, '\n')
	b = bytesTrimSuffix(b, '\r')
	return b
}

func bytesTrimSuffix(b []byte, c byte) []byte {
	if len(b) > 0 && b[len(b)-1] == c {
		return b[:len(b)-1]
	}
	return b
}
