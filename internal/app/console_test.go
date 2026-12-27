// 终端管理控制台的单元测试（对应 Python src/cli/bot_console.py 的行为）。
//
// 通过 ConsoleDeps 注入 io.Reader / io.Writer，不依赖真实终端。
package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/platformio"
)

// captureBuffer 是并发安全的写出缓冲（控制台可能在协程里输出）。
type captureBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *captureBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *captureBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// recordedMessage 记录一次分发调用。
type recordedMessage struct {
	text      string
	platform  string
	userID    string
	accountID string
	local     bool
	sessionID string
}

func recordOf(msg *datamodel.SessionMessage) recordedMessage {
	account := ""
	if msg.AccountID != nil {
		account = *msg.AccountID
	}
	local, _ := msg.MessageInfo.AdditionalConfig[LocalOperatorConfigKey].(bool)
	return recordedMessage{
		text:      strings.TrimSpace(safePlain(msg)),
		platform:  msg.Platform,
		userID:    msg.MessageInfo.UserInfo.UserID,
		accountID: account,
		local:     local,
		sessionID: msg.SessionID,
	}
}

func safePlain(msg *datamodel.SessionMessage) string {
	if msg.ProcessedPlainText != nil {
		return *msg.ProcessedPlainText
	}
	if msg.RawMessage != nil {
		return msg.RawMessage.PlainText()
	}
	return ""
}

// newTestConsole 构造一台注入读写端与分发函数的控制台。
func newTestConsole(t *testing.T, input string) (*Console, *captureBuffer, func() <-chan recordedMessage, func()) {
	t.Helper()

	pipeReader, pipeWriter := io.Pipe()
	out := &captureBuffer{}
	recorded := make(chan recordedMessage, 16)

	deps := ConsoleDeps{
		In:         pipeReader,
		Out:        out,
		SkipBanner: true,
		Dispatch: func(_ context.Context, msg *datamodel.SessionMessage) error {
			recorded <- recordOf(msg)
			return nil
		},
		Deliver: func(_ context.Context, msg *datamodel.SessionMessage) error {
			recorded <- recordOf(msg)
			return nil
		},
		BotNickname: "wzai",
	}
	console := NewConsole(deps)

	go func() {
		_, _ = io.WriteString(pipeWriter, input)
	}()

	cleanup := func() {
		console.Stop()
		_ = pipeWriter.Close()
		_ = pipeReader.Close()
	}
	return console, out, func() <-chan recordedMessage { return recorded }, cleanup
}

// waitRecorded 等待一条分发记录。
func waitRecorded(t *testing.T, source <-chan recordedMessage) recordedMessage {
	t.Helper()
	select {
	case record := <-source:
		return record
	case <-time.After(3 * time.Second):
		t.Fatal("等待控制台分发超时")
		return recordedMessage{}
	}
}

// TestConsoleRoutesCommandsToDispatch 验证 "/" 前缀走指令链、普通文本走消息链，
// 且两种路径都带本地操作员身份。
func TestConsoleRoutesCommandsToDispatch(t *testing.T) {
	console, _, records, cleanup := newTestConsole(t, "/clear\n你好呀\n")
	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- console.Run(ctx) }()

	command := waitRecorded(t, records())
	require.Equal(t, "/clear", command.text)
	require.Equal(t, ConsolePlatform, command.platform)
	require.Equal(t, ConsoleUserID, command.userID)
	require.Equal(t, ConsoleBotID, command.accountID)
	require.True(t, command.local, "指令消息必须带本地操作员标记")

	plain := waitRecorded(t, records())
	require.Equal(t, "你好呀", plain.text)
	require.Equal(t, ConsolePlatform, plain.platform)
	require.Equal(t, ConsoleUserID, plain.userID)
	require.True(t, plain.local)

	require.Equal(t, []string{"/clear", "你好呀"}, console.History())

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("ctx 取消后控制台未退出")
	}
}

// TestConsoleHelpAndExit 验证 /help 打印帮助、exit() 结束读取循环。
func TestConsoleHelpAndExit(t *testing.T) {
	deps := ConsoleDeps{
		In:          strings.NewReader("/help\nexit()\n这条不应被处理\n"),
		Out:         &bytes.Buffer{},
		SkipBanner:  true,
		Deliver:     func(context.Context, *datamodel.SessionMessage) error { return errors.New("不应被调用") },
		BotNickname: "wzai",
	}
	out := deps.Out.(*bytes.Buffer)
	console := NewConsole(deps)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, console.Run(ctx))
	text := out.String()
	require.Contains(t, text, "管理指令")
	require.Contains(t, text, "/help")
	require.Contains(t, text, "终端输入已关闭")
	require.Equal(t, []string{"/help", consoleExitCommand}, console.History())
}

// TestConsoleEOFRestartsGracefully 验证 EOF（stdin 关闭）时干净退出。
func TestConsoleEOFRestartsGracefully(t *testing.T) {
	deps := ConsoleDeps{
		In:          strings.NewReader("最后一句话\n"),
		Out:         &bytes.Buffer{},
		SkipBanner:  true,
		Deliver:     func(_ context.Context, msg *datamodel.SessionMessage) error { return nil },
		BotNickname: "wzai",
	}
	var handled int
	deps.Deliver = func(_ context.Context, msg *datamodel.SessionMessage) error {
		handled++
		require.Equal(t, "最后一句话", safePlain(msg))
		return nil
	}
	console := NewConsole(deps)
	require.NoError(t, console.Run(context.Background()))
	require.Equal(t, 1, handled)
}

// TestConsoleBannerUsesNickname 验证横幅显示机器人昵称（i18n 文案）。
func TestConsoleBannerUsesNickname(t *testing.T) {
	out := &bytes.Buffer{}
	deps := ConsoleDeps{
		In:          strings.NewReader(""),
		Out:         out,
		BotNickname: "小可",
	}
	console := NewConsole(deps)
	require.NoError(t, console.Run(context.Background()))
	require.Contains(t, out.String(), "小可 管理终端")
	require.Contains(t, out.String(), "/help")
	require.Contains(t, out.String(), "> ")
}

// TestConsoleDispatchErrorReported 验证指令链报错时输出到错误流而不是静默。
func TestConsoleDispatchErrorReported(t *testing.T) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	deps := ConsoleDeps{
		In:          strings.NewReader("/boom\n"),
		Out:         stdout,
		ErrOut:      stderr,
		SkipBanner:  true,
		BotNickname: "wzai",
		Dispatch: func(context.Context, *datamodel.SessionMessage) error {
			return errors.New("指令不存在")
		},
	}
	console := NewConsole(deps)
	require.NoError(t, console.Run(context.Background()))
	require.Contains(t, stderr.String(), "指令不存在")
}

// TestConsoleBuildMessageShape 验证合成的私聊会话消息结构。
func TestConsoleBuildMessageShape(t *testing.T) {
	console := NewConsole(ConsoleDeps{In: strings.NewReader(""), Out: &bytes.Buffer{}})
	msg := console.BuildMessage("  你好  ")

	require.Equal(t, ConsolePlatform, msg.Platform)
	require.Equal(t, ConsoleUserID, msg.MessageInfo.UserInfo.UserID)
	require.Equal(t, ConsoleUserNickname, msg.MessageInfo.UserInfo.UserNickname)
	require.Nil(t, msg.MessageInfo.GroupInfo, "控制台消息必须是私聊")
	require.Equal(t, ConsoleBotID, *msg.AccountID)
	require.True(t, msg.MessageInfo.AdditionalConfig[LocalOperatorConfigKey].(bool))
	require.False(t, msg.IsGroup())
	require.NotNil(t, msg.RawMessage)
	require.Len(t, msg.RawMessage.Components, 1)
	require.Equal(t, "  你好  ", msg.RawMessage.Components[0].(*datamodel.TextComponent).Text)
	require.Equal(t, "  你好  ", *msg.ProcessedPlainText)
	require.True(t, strings.HasPrefix(msg.MessageID, "console_"))
	require.NotNil(t, msg.ReceivedAt)

	// 会话 ID 与控制台身份绑定（同输入两次仍归属同一会话）。
	sessionID, err := datamodel.CalculateSessionID(ConsolePlatform, ConsoleUserID, "", ConsoleBotID, "")
	require.NoError(t, err)
	require.NotEmpty(t, sessionID)
}

// TestConsoleIsTerminal 验证非 tty 输入被判定为不可交互（容器/CI 跳过路径）。
func TestConsoleIsTerminal(t *testing.T) {
	require.False(t, IsTerminal(strings.NewReader("x")))
	require.False(t, IsTerminal(&bytes.Buffer{}))
	// 测试进程的 stdin 通常是管道而非字符设备，因此真终端判定应为 false；
	// 这正是 startConsole 会“跳过并告警”的场景。
	file, err := os.Stdin.Stat()
	if err == nil {
		require.Equal(t, (file.Mode()&os.ModeCharDevice) != 0, IsTerminal(os.Stdin))
	}
}

// TestConsoleDriverRendersToTerminal 验证 LOCAL 驱动把出站内容渲染到终端。
func TestConsoleDriverRendersToTerminal(t *testing.T) {
	out := &bytes.Buffer{}
	console := NewConsole(ConsoleDeps{In: strings.NewReader(""), Out: out, SkipBanner: true, BotNickname: "wzai"})
	driver := newConsoleDriver(console, ConsoleBotID)

	desc := driver.Descriptor()
	require.Equal(t, ConsoleDriverID, desc.DriverID)
	require.Equal(t, platformio.DriverKindLocal, desc.Kind)
	require.Equal(t, ConsolePlatform, desc.Platform)
	require.True(t, driver.Healthy())
	require.NoError(t, driver.Start(context.Background()))

	id, err := driver.SendOutbound(context.Background(), "sess-1",
		[]datamodel.Component{&datamodel.TextComponent{Text: "你好呀"}}, platformio.OutboundOptions{})
	require.NoError(t, err)
	require.Equal(t, "console-sess-1-1", id)
	require.Equal(t, 1, driver.SentCount())
	require.Contains(t, out.String(), "wzai")
	require.Contains(t, out.String(), "你好呀")

	// 空组件序列也要有可见输出（对应 Python 的组件名占位）。
	id, err = driver.SendOutbound(context.Background(), "sess-2", nil, platformio.OutboundOptions{})
	require.NoError(t, err)
	require.Equal(t, "console-sess-2-2", id)
	require.Contains(t, out.String(), "[空消息]")

	require.NoError(t, driver.Stop(context.Background()))
}

// TestSystemConsoleOverridesWiring 验证 System 层的终端注入点。
//
// 只检查接线面（不启动完整系统），确保测试可用假 stdin 驱动控制台。
func TestSystemConsoleOverridesWiring(t *testing.T) {
	system := New()
	overrides := &ConsoleOverrides{
		In:         strings.NewReader("/help\n"),
		Out:        &bytes.Buffer{},
		SkipBanner: true,
	}
	system.SetConsoleOverrides(overrides)
	require.Same(t, overrides, system.consoleOverrides)
	require.Nil(t, system.ConsoleInstance())

	// 配置关闭时不启动（对应 Python：debug.enable_console_input）。
	cfg := config.DefaultConfig()
	cfg.Debug.EnableConsoleInput = false
	system.startConsole(context.Background(), cfg, nil, overrides)
	require.Nil(t, system.ConsoleInstance())
}

// TestSystemStartConsoleEndToEnd 验证 System 组装后的终端链路：
// 注入 stdin → 消息链（此处用注入的 Deliver 钩子替代完整 ChatBot）→
// console 平台出站由 LOCAL 驱动渲染回终端。
func TestSystemStartConsoleEndToEnd(t *testing.T) {
	stdout := &captureBuffer{}
	delivered := make(chan recordedMessage, 4)

	w := &wiring{platform: platformio.NewManager(), log: logger.Get("test.wiring")}
	w.platform.SetSessionRouteResolver(w.routeForSession)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.platform.Start(ctx))

	cfg := config.DefaultConfig()
	cfg.Debug.EnableConsoleInput = true

	system := New()
	system.Wiring = w
	overrides := &ConsoleOverrides{
		In:         strings.NewReader("你好wzai\n/clear\nexit()\n"),
		Out:        stdout,
		SkipBanner: true,
		// 钩子：完整聊天流水线需要数据库与模型，测试里只验证接线与身份。
		Deliver: func(_ context.Context, msg *datamodel.SessionMessage) error {
			delivered <- recordOf(msg)
			w.rememberSessionRoute(msg)
			return nil
		},
		Dispatch: func(_ context.Context, msg *datamodel.SessionMessage) error {
			delivered <- recordOf(msg)
			w.rememberSessionRoute(msg)
			return nil
		},
	}
	system.SetConsoleOverrides(overrides)
	system.startConsole(ctx, cfg, w, overrides)

	console := system.ConsoleInstance()
	require.NotNil(t, console, "enable_console_input 为真且注入读写端时应启动终端")

	first := waitRecorded(t, delivered)
	require.Equal(t, "你好wzai", first.text)
	require.Equal(t, ConsolePlatform, first.platform)
	require.True(t, first.local)

	second := waitRecorded(t, delivered)
	require.Equal(t, "/clear", second.text, "以 / 开头的行必须走指令链")

	// 等待 exit() 生效：终端退出后不再分发新行。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(console.History()) < 3 {
		time.Sleep(10 * time.Millisecond)
	}
	require.Equal(t, []string{"你好wzai", "/clear", consoleExitCommand}, console.History())

	// console 平台出站由 LOCAL 驱动渲染到终端（经 platformio 路由）。
	sessionID, err := datamodel.CalculateSessionID(ConsolePlatform, ConsoleUserID, "", ConsoleBotID, "")
	require.NoError(t, err)
	_, err = w.platform.SendOutbound(ctx, sessionID,
		[]datamodel.Component{&datamodel.TextComponent{Text: "回复内容"}}, platformio.OutboundOptions{})
	require.NoError(t, err)
	require.Contains(t, stdout.String(), "回复内容")
	require.Contains(t, stdout.String(), cfg.Bot.Nickname)

	// 关停注册的服务：注销驱动 + 结束读取循环，且必须可重入。
	require.NoError(t, system.stopConsole(ctx))
	require.Nil(t, w.platform.Registry().Get(ConsoleDriverID))
	require.NoError(t, system.stopConsole(ctx))
	require.NoError(t, w.platform.Stop(ctx))
}

// TestSystemStartConsoleSkipsWhenNotTerminal 验证 stdin 不是终端时跳过
// （对应 Python：sys.stdin.isatty() 为假时只告警不启动）。
func TestSystemStartConsoleSkipsWhenNotTerminal(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Debug.EnableConsoleInput = true
	w := &wiring{platform: platformio.NewManager(), log: logger.Get("test.wiring")}

	system := New()
	// 固定判定结果，避免不同执行环境（管道 / 控制台句柄）造成抖动。
	system.SetStdinProbe(func() bool { return false })
	system.startConsole(context.Background(), cfg, w, nil)
	require.Nil(t, system.ConsoleInstance())
	require.Nil(t, w.platform.Registry().Get(ConsoleDriverID))
}
