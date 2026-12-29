package app

// 本文件实现交互式终端管理控制台。
//
// 对应 Python：src/cli/bot_console.py
//   - BotConsole.run：显示横幅 → 读取输入行 → /help / exit() → 其余交给正式链路；
//   - BotConsole._build_message：以“本地操作员”身份构造私聊 SessionMessage；
//   - BotConsoleDriver：注册 LOCAL 驱动，把 Bot 出站消息渲染回终端；
//   - src/main.py MainSystem.schedule_tasks：debug.enable_console_input 且
//     stdin 是 tty 时才启动，否则跳过并告警。

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maibot/maibot/internal/authz"
	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/i18n"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/computer"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/platformio"
	"github.com/maibot/maibot/internal/wzai"
)

// 控制台平台的身份常量。
//
// 对应 Python：src/core/local_operator.py。Go 版按移植规格使用
// platform="console" / user="operator"（Python 原文是 bot_console / local_operator）。
const (
	// ConsolePlatform 是控制台消息所属平台名。
	ConsolePlatform = "console"
	// ConsoleUserID 是本地操作员的 user_id。
	ConsoleUserID = "operator"
	// ConsoleUserNickname 是本地操作员的显示名。
	ConsoleUserNickname = "本地操作员"
	// ConsoleBotID 是控制台侧的机器人账号 ID（self_id）。
	ConsoleBotID = "__wzai_console_bot__"
	// ConsoleDriverID 是渲染到终端的 LOCAL 驱动 ID（Python：local.bot_console）。
	ConsoleDriverID = "local.console"
	// LocalOperatorConfigKey 标记消息来自本地操作员
	//（Python：LOCAL_OPERATOR_CONFIG_KEY）。
	LocalOperatorConfigKey = "is_local_operator"
	// consoleExitCommand 是关闭终端输入的输入（Python：exit()）。
	consoleExitCommand = "exit()"
)

// ConsoleDeps 是控制台依赖的注入点（测试可直接替换读写端与分发函数）。
type ConsoleDeps struct {
	// In 是输入来源，nil 时使用 os.Stdin。
	In io.Reader
	// Out 是输出目标，nil 时使用 os.Stdout。
	Out io.Writer
	// ErrOut 是错误输出目标，nil 时使用 Out。
	ErrOut io.Writer
	// Dispatch 处理以 "/" 开头的指令行（接入 ChatBot 正式命令链）。
	Dispatch func(ctx context.Context, msg *datamodel.SessionMessage) error
	// Deliver 处理普通文本（走心流接收器，会话由 chat_manager 解析）。
	Deliver func(ctx context.Context, msg *datamodel.SessionMessage) error
	// BotNickname 用于横幅与回复标题。
	BotNickname string
	// Prompt 是输入提示符，空时使用 "> "。
	Prompt string
	// SkipBanner 为真时不打印横幅（测试用）。
	SkipBanner bool
}

// stdinInteractive 判定当前 stdin 是否可交互。
//
// 抽成方法是为了让测试可以固定判定结果（不同执行环境 go test 的 stdin
// 可能是管道也可能是控制台句柄）。
func (s *System) stdinInteractive() bool {
	if s.stdinProbe != nil {
		return s.stdinProbe()
	}
	return StdinIsTerminal()
}

// SetStdinProbe 覆盖终端判定（测试用，必须在 Initialize 之前调用）。
func (s *System) SetStdinProbe(probe func() bool) {
	s.mu.Lock()
	s.stdinProbe = probe
	s.mu.Unlock()
}

// Console 是交互式本地管理终端。
type Console struct {
	deps ConsoleDeps
	log  *logger.Logger

	mu       sync.Mutex
	lines    []string // 输入历史（对应 prompt_toolkit InMemoryHistory）
	quit     chan struct{}
	closed   bool
	lastText string       // 最近一次投递的文本（回执展示用）
	seq      atomic.Int64 // 消息 ID 计数（避免同纳秒碰撞）
}

// NewConsole 创建控制台。
func NewConsole(deps ConsoleDeps) *Console {
	if deps.In == nil {
		deps.In = os.Stdin
	}
	if deps.Out == nil {
		deps.Out = os.Stdout
	}
	if deps.ErrOut == nil {
		deps.ErrOut = deps.Out
	}
	if deps.Prompt == "" {
		deps.Prompt = "> "
	}
	return &Console{deps: deps, log: logger.Get("bot_console"), quit: make(chan struct{})}
}

// IsTerminal 判断输入是否为交互式终端
// （对应 Python：sys.stdin.isatty()；非 tty 时跳过，避免容器里挂住）。
func IsTerminal(r io.Reader) bool {
	file, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

// StdinIsTerminal 判断进程 stdin 是否为终端。
func StdinIsTerminal() bool { return IsTerminal(os.Stdin) }

// Run 读取输入行并分发，直到 ctx 取消、EOF 或收到 exit()。
//
// 读取放在独立协程里：stdin 阻塞读取无法被 ctx 打断，因此取消时只做
// “放弃等待”处理，保证关停路径不会被终端输入卡住。
func (c *Console) Run(ctx context.Context) error {
	if !c.deps.SkipBanner {
		c.showBanner()
	}

	type lineResult struct {
		line string
		err  error
	}
	lines := make(chan lineResult, 8)
	reader := bufio.NewReader(c.deps.In)

	go func() {
		for {
			line, err := reader.ReadString('\n')
			select {
			case lines <- lineResult{line: line, err: err}:
			case <-c.quit:
				return
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			c.close()
			return nil
		case <-c.quit:
			c.close()
			return nil
		case res := <-lines:
			text := strings.TrimSpace(stripCarriageReturn(res.line))
			if res.err != nil && text == "" {
				c.writeln(i18n.T("console.closed", "终端输入已关闭"))
				c.close()
				if errors.Is(res.err, io.EOF) {
					return nil
				}
				return res.err
			}
			if text != "" {
				c.remember(text)
				if strings.EqualFold(text, consoleExitCommand) {
					c.writeln(i18n.T("console.closed_bot_running", "终端输入已关闭，Bot 将继续运行"))
					c.close()
					return nil
				}
				if err := c.handleLine(ctx, text); err != nil {
					c.log.Errorf("处理终端输入失败: %v", err)
					fmt.Fprintf(c.deps.ErrOut, "错误: %v\n", err)
				}
			}
			c.writePrompt()
		}
	}
}

// Stop 主动结束控制台循环（幂等，供生命周期关停调用）。
func (c *Console) Stop() { c.close() }

// handleLine 分发一行输入："/" 前缀走指令链，其余走心流接收器。
func (c *Console) handleLine(ctx context.Context, text string) error {
	switch {
	case text == "/help":
		c.showHelp()
		return nil
	case strings.HasPrefix(text, "/"):
		if c.deps.Dispatch == nil {
			return errors.New("指令链未接线")
		}
		return c.deps.Dispatch(ctx, c.BuildMessage(text))
	default:
		if c.deps.Deliver == nil {
			return errors.New("消息链未接线")
		}
		c.mu.Lock()
		c.lastText = text
		c.mu.Unlock()
		return c.deps.Deliver(ctx, c.BuildMessage(text))
	}
}

// BuildMessage 构造带本地操作员身份的私聊会话消息。
//
// 对应 Python：BotConsole._build_message。
func (c *Console) BuildMessage(text string) *datamodel.SessionMessage {
	now := time.Now()
	messageID := fmt.Sprintf("console_%d_%d", now.UnixNano(), c.sequence())
	account := ConsoleBotID
	message := &datamodel.SessionMessage{
		MessageID:  messageID,
		Timestamp:  now,
		ReceivedAt: &now,
		Platform:   ConsolePlatform,
		AccountID:  &account,
		MessageInfo: datamodel.MessageInfo{
			UserInfo: datamodel.UserInfo{
				UserID:       ConsoleUserID,
				UserNickname: ConsoleUserNickname,
			},
			GroupInfo: nil,
			AdditionalConfig: map[string]any{
				LocalOperatorConfigKey: true,
			},
		},
	}
	sequence := datamodel.NewMessageSequence()
	sequence.Add(&datamodel.TextComponent{Text: text})
	message.RawMessage = sequence
	plain := text
	message.ProcessedPlainText = &plain

	// 预先算好 session_id：ChatBot.ReceiveMessage 会用同样输入重算（结果一致），
	// 但接线层的 session→route 映射需要在出站前就能查到归属。
	if sessionID, err := datamodel.CalculateSessionID(ConsolePlatform, ConsoleUserID, "", ConsoleBotID, ""); err == nil {
		message.SessionID = sessionID
	}
	return message
}

// showBanner 打印终端说明（对应 Python：BotConsole._show_banner）。
func (c *Console) showBanner() {
	title := strings.TrimSpace(c.deps.BotNickname)
	if title == "" {
		title = "wzai"
	}
	c.writeln("──── " + i18n.T("console.title", title+" 管理终端") + " ────")
	c.writeln(i18n.T("console.banner_hint", "输入消息或管理指令，使用 /help 查看帮助"))
	c.writeln(i18n.T("console.banner_keys", "exit() 关闭终端输入 | Ctrl+C 退出 Bot"))
	c.writePrompt()
}

// showHelp 打印指令帮助（对应 Python：BotConsole._show_help）。
func (c *Console) showHelp() {
	lines := []string{
		i18n.T("console.help_title", "管理指令"),
		i18n.T("console.help_help", "- /help：显示本帮助"),
		i18n.T("console.help_clear", "- /clear：清空当前会话的推理历史"),
		i18n.T("console.help_offline", "- /offline：关闭当前所有适配器插件"),
		i18n.T("console.help_online", "- /online：恢复本次运行中由 /offline 关闭的插件"),
		i18n.T("console.help_pm", "- /pm help：查看插件与组件管理指令"),
		i18n.T("console.help_exit", "- "+consoleExitCommand+"：关闭终端输入，Bot 继续运行"),
		i18n.T("console.help_text", "- 其他文本：作为本地操作员消息进入正式聊天处理链"),
	}
	for _, line := range lines {
		c.writeln(line)
	}
}

// writePrompt 输出提示符。
func (c *Console) writePrompt() {
	fmt.Fprint(c.deps.Out, c.deps.Prompt)
}

func (c *Console) writeln(text string) { fmt.Fprintln(c.deps.Out, text) }

// PrintBotReply 把 Bot 的出站消息渲染到终端（对应 BotConsoleDriver.send_message）。
func (c *Console) PrintBotReply(text string) {
	title := strings.TrimSpace(c.deps.BotNickname)
	if title == "" {
		title = "wzai"
	}
	if strings.TrimSpace(text) == "" {
		text = i18n.T("console.empty_message", "[空消息]")
	}
	c.writeln(fmt.Sprintf("┌─ %s ─┐\n│ %s\n└──────┘", title, text))
}

// remember 记录输入历史（对应 prompt_toolkit InMemoryHistory）。
func (c *Console) remember(line string) {
	c.mu.Lock()
	c.lines = append(c.lines, line)
	if len(c.lines) > 200 {
		c.lines = c.lines[len(c.lines)-200:]
	}
	c.mu.Unlock()
}

// History 返回输入历史副本。
func (c *Console) History() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string{}, c.lines...)
}

// LastSentText 返回最近一次投递的普通文本。
func (c *Console) LastSentText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastText
}

// close 结束读取循环（幂等）。
func (c *Console) close() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.quit)
	}
	c.mu.Unlock()
}

// stripCarriageReturn 去掉 Windows 换行残留的 \r。
func stripCarriageReturn(line string) string { return strings.TrimSuffix(line, "\r") }

// consoleDriver 把控制台平台的出站消息渲染到终端。
//
// 对应 Python：cli/bot_console.py 的 BotConsoleDriver（DriverKind.LOCAL）。
type consoleDriver struct {
	mu      sync.Mutex
	console *Console
	desc    platformio.DriverDescriptor
	sent    int
}

// newConsoleDriver 构造控制台 LOCAL 驱动。
func newConsoleDriver(console *Console, accountID string) *consoleDriver {
	account := accountID
	scope := ""
	return &consoleDriver{
		console: console,
		desc: platformio.MustRouteKeyDesc(ConsolePlatform, &account, &scope,
			platformio.DriverKindLocal, ConsoleDriverID),
	}
}

// Descriptor 返回驱动描述。
func (d *consoleDriver) Descriptor() platformio.DriverDescriptor { return d.desc }

// Start 无需初始化资源。
func (d *consoleDriver) Start(context.Context) error { return nil }

// Stop 无需释放资源。
func (d *consoleDriver) Stop(context.Context) error { return nil }

// Healthy 控制台始终可用（终端在则能显示）。
func (d *consoleDriver) Healthy() bool { return true }

// SendOutbound 把出站内容渲染到终端并返回内部消息 ID。
func (d *consoleDriver) SendOutbound(_ context.Context, sessionID string,
	components []datamodel.Component, _ platformio.OutboundOptions) (string, error) {
	texts := make([]string, 0, len(components))
	for _, comp := range components {
		if comp == nil {
			continue
		}
		if plain := comp.ToPlainText(); plain != "" {
			texts = append(texts, plain)
		}
	}
	if d.console != nil {
		d.console.PrintBotReply(strings.Join(texts, " "))
	}
	d.mu.Lock()
	d.sent++
	sequence := d.sent
	d.mu.Unlock()
	return fmt.Sprintf("console-%s-%d", sessionID, sequence), nil
}

// SentCount 返回渲染到终端的出站条数。
func (d *consoleDriver) SentCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sent
}

// 编译期检查：控制台驱动必须满足 platformio.Driver。
var _ platformio.Driver = (*consoleDriver)(nil)

// sequence 返回单调递增的消息序号（避免同一纳秒内的 ID 碰撞）。
func (c *Console) sequence() int64 { return c.seq.Add(1) }

// ---- 与 wiring / platform IO 的接线 ----

type groupContextOverride struct {
	personality   string
	replyStyle    string
	memoryEnabled *bool
}

// applySessionSandboxTarget records a session-scoped group sandbox_target
// override (empty string clears it) and updates an already live runtime.
func (w *wiring) applySessionSandboxTarget(sessionID, target string) {
	if w == nil || sessionID == "" {
		return
	}
	target = strings.TrimSpace(target)
	if target == "" {
		w.sandboxTargets.Delete(sessionID)
	} else {
		w.sandboxTargets.Store(sessionID, target)
	}
	if v, ok := w.liveRuntimes.Load(sessionID); ok {
		if rt, ok := v.(*wzai.Runtime); ok && rt != nil {
			rt.SetSandboxTarget(target)
		}
	}
}

// inboundRequestContext attaches a group-scoped model override carried by the
// inbound message to ctx (per-request value; never process-global).
func inboundRequestContext(ctx context.Context, msg *datamodel.SessionMessage) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if msg == nil || msg.ModelOverride == nil {
		return ctx
	}
	ov := msg.ModelOverride
	cp := llm.ModelOverride{Provider: ov.Provider, BaseURL: ov.BaseURL, Model: ov.Model, APIKey: ov.APIKey}
	if cp.IsZero() {
		return ctx
	}
	return llm.WithModelOverride(ctx, cp)
}

// applySessionOverrides records per-session group model overrides and the
// canonical user key (IM identity merge) before the message enters the
// pipeline, and updates an already live runtime if present.
func (w *wiring) applySessionOverrides(msg *datamodel.SessionMessage) {
	if msg == nil || msg.SessionID == "" {
		return
	}
	if ov := msg.ModelOverride; ov != nil && (ov.Provider != "" || ov.BaseURL != "" || ov.Model != "" || ov.APIKey != "") {
		cp := llm.ModelOverride{Provider: ov.Provider, BaseURL: ov.BaseURL, Model: ov.Model, APIKey: ov.APIKey}
		w.modelOverrides.Store(msg.SessionID, cp)
		if v, ok := w.liveRuntimes.Load(msg.SessionID); ok {
			if rt, ok := v.(*wzai.Runtime); ok && rt != nil {
				rt.SetModelOverride(&cp)
			}
		}
	} else {
		w.modelOverrides.Delete(msg.SessionID)
		if v, ok := w.liveRuntimes.Load(msg.SessionID); ok {
			if rt, ok := v.(*wzai.Runtime); ok && rt != nil {
				rt.SetModelOverride(nil)
			}
		}
	}
	canonical := strings.TrimSpace(msg.CanonicalUserID)
	if canonical != "" {
		w.sessionCanonical.Store(msg.SessionID, canonical)
	} else {
		w.sessionCanonical.Delete(msg.SessionID)
	}
	if msg.GroupPersonality != "" || msg.GroupReplyStyle != "" || msg.GroupMemoryEnabled != nil {
		cp := groupContextOverride{personality: msg.GroupPersonality, replyStyle: msg.GroupReplyStyle}
		if msg.GroupMemoryEnabled != nil {
			v := *msg.GroupMemoryEnabled
			cp.memoryEnabled = &v
		}
		w.sessionGroupCtx.Store(msg.SessionID, cp)
	} else {
		w.sessionGroupCtx.Delete(msg.SessionID)
	}
	if v, ok := w.liveRuntimes.Load(msg.SessionID); ok {
		if rt, ok := v.(*wzai.Runtime); ok && rt != nil {
			rt.SetCanonicalUserID(canonical)
			rt.SetGroupContext(msg.GroupPersonality, msg.GroupReplyStyle, msg.GroupMemoryEnabled)
		}
	}
}

// dispatchInbound 把一条入站消息送入聊天流水线与心流（wiring 与终端共用）。
//
// 权限联动：每次入站消息刷新对应会话的主体身份，
// 使工具调用的权限随"谁在说话"变化（authz.Policy 判定依据）。
func (w *wiring) dispatchInbound(ctx context.Context, msg *datamodel.SessionMessage) {
	// 防伪造：internal 平台的入站消息必须携带本进程签名。
	// 外部平台（qq 等）消息不走这里；伪造的 internal 消息直接丢弃。
	if strings.EqualFold(msg.Platform, "internal") {
		if !w.verifyInternalMessage(msg) {
			w.log.Warnf("拒绝未签名的 internal 平台消息: message_id=%s", msg.MessageID)
			return
		}
	}

	// 会话的 Agent 归属：优先消息自带，其次沿用该会话已登记的归属
	// （触发器/内部事件等后续消息），不猜测其他 Agent。
	if msg.AgentID != 0 {
		w.sessionAgents.Store(msg.SessionID, msg.AgentID)
	} else if v, ok := w.sessionAgents.Load(msg.SessionID); ok {
		if id, ok := v.(uint); ok {
			msg.AgentID = id
		}
	}
	w.applySessionOverrides(msg)
	// 群级 sandbox_target 由 inbound 请求 context 携带（plugin human 在派发时
	// 按当前消息的群覆盖绑定），这里绑定到该 session 的运行时，不跨会话共享。
	if target, marked := computer.GroupTargetFromContext(ctx); marked {
		w.applySessionSandboxTarget(msg.SessionID, target)
	}
	callCtx := inboundRequestContext(ctx, msg)
	if msg.AgentID != 0 {
		callCtx = computer.WithAgentID(callCtx, msg.AgentID)
	}
	// 刷新主体身份（本地控制台消息视为本机来源，权限最高）。
	isLocal := strings.EqualFold(msg.Platform, "console")
	w.updateRuntimePrincipal(msg.SessionID, msg.Platform,
		msg.MessageInfo.UserInfo.UserID, isLocal, msg.AgentID)

	if w.chat != nil {
		w.chat.MessageProcess(callCtx, msg)
	}
	w.rememberSessionRoute(msg)
	if w.receiver != nil {
		if err := w.receiver.ProcessMessage(callCtx, msg); err != nil {
			w.log.Errorf("心流接收消息失败: %v", err)
		}
	}
}

// verifyInternalMessage 校验 internal 平台消息的 HMAC 签名。
//
// 签名由 authz.SignInternal 生成（触发器/定时任务注入时携带），
// 消息元数据键为 internal_signature；缺失或不匹配一律拒绝。
func (w *wiring) verifyInternalMessage(msg *datamodel.SessionMessage) bool {
	if msg == nil {
		return false
	}
	sig, _ := msg.MessageInfo.AdditionalConfig["internal_signature"].(string)
	if sig == "" {
		return false
	}
	return authz.VerifyInternal(msg.Platform, msg.MessageInfo.UserInfo.UserID, sig, time.Now())
}

// sessionRoute 是会话的路由归属（platform / account / scope）。
type sessionRoute struct {
	platform string
	account  string
	scope    string
}

// rememberSessionRoute 记录 session_id → 路由归属的映射。
//
// platformio.Manager 需要从 sessionID 反推平台，而 session_id 本身是 MD5
// 摘要不可逆（见 manager.go splitSessionRoute 的注释），因此由知道平台归属的
// 接线层登记映射；终端与 WebUI 等本地平台尤其依赖这条路径。
func (w *wiring) rememberSessionRoute(msg *datamodel.SessionMessage) {
	if msg == nil || msg.SessionID == "" || msg.Platform == "" {
		return
	}
	route := sessionRoute{platform: strings.ToLower(strings.TrimSpace(msg.Platform))}
	if msg.AccountID != nil {
		route.account = strings.TrimSpace(*msg.AccountID)
	}
	if msg.Scope != nil {
		route.scope = strings.TrimSpace(*msg.Scope)
	}
	w.sessionRoutes.Store(msg.SessionID, route)
}

// routeForSession 实现 platformio.SessionRouteResolver：
// 返回会话对应的路由三元组（未登记时 platform 为空，由 Manager 退回字面量约定）。
func (w *wiring) routeForSession(sessionID string) (string, string, string) {
	value, ok := w.sessionRoutes.Load(sessionID)
	if !ok {
		return "", "", ""
	}
	route, ok := value.(sessionRoute)
	if !ok || route.platform == "" {
		return "", "", ""
	}
	return route.platform, route.account, route.scope
}

// consoleDispatch 把终端指令行送入 ChatBot 正式命令链（/clear、/pm 等）。
func (w *wiring) consoleDispatch(ctx context.Context, msg *datamodel.SessionMessage) error {
	if w.chat == nil {
		return errors.New("聊天流水线未初始化")
	}
	if err := w.chat.ReceiveMessage(ctx, msg); err != nil {
		return fmt.Errorf("终端指令处理失败: %w", err)
	}
	w.rememberSessionRoute(msg)
	return nil
}

// consoleDeliver 把终端普通文本交给心流接收器，会话由 chat_manager 解析。
//
// 对应 Python：BotConsole._dispatch_input → chat_bot.receive_message。
func (w *wiring) consoleDeliver(ctx context.Context, msg *datamodel.SessionMessage) error {
	if w.chat != nil {
		if err := w.chat.ReceiveMessage(ctx, msg); err != nil {
			return fmt.Errorf("终端消息处理失败: %w", err)
		}
	}
	w.rememberSessionRoute(msg)
	if w.receiver != nil {
		if err := w.receiver.ProcessMessage(ctx, msg); err != nil {
			return fmt.Errorf("心流接收终端消息失败: %w", err)
		}
	}
	return nil
}

// startConsole 按配置启动终端控制台。
//
// 对应 Python：src/main.py MainSystem.schedule_tasks 的
// debug.enable_console_input + sys.stdin.isatty() 分支。
// overrides 非空时（测试 / 嵌入场景）跳过 tty 判定并使用注入的读写端与钩子。
func (s *System) startConsole(ctx context.Context, cfg *config.Config, w *wiring, overrides *ConsoleOverrides) {
	if cfg == nil || w == nil {
		return
	}
	if !cfg.Debug.EnableConsoleInput {
		return
	}
	if overrides == nil && !s.stdinInteractive() {
		s.log.Warn(i18n.T("console.stdin_not_tty", "终端输入已配置为启用，但当前 stdin 不是交互式终端，已跳过"))
		return
	}

	deps := ConsoleDeps{
		Dispatch:    w.consoleDispatch,
		Deliver:     w.consoleDeliver,
		BotNickname: cfg.Bot.Nickname,
	}
	if overrides != nil {
		deps.In = overrides.In
		deps.Out = overrides.Out
		deps.ErrOut = overrides.ErrOut
		deps.SkipBanner = overrides.SkipBanner
		if overrides.Dispatch != nil {
			deps.Dispatch = overrides.Dispatch
		}
		if overrides.Deliver != nil {
			deps.Deliver = overrides.Deliver
		}
	}

	console := NewConsole(deps)
	s.mu.Lock()
	s.console = console
	s.mu.Unlock()

	// 注册终端 LOCAL 驱动与发送路由（对应 BotConsole._register_output_driver），
	// 使 Bot 面向 console 平台的出站消息渲染回终端。
	// RegisterDriver 会按描述符自动绑定收发路由（console::<account>），
	// 因此出站给控制台会话时能命中这个 LOCAL 驱动。
	driver := newConsoleDriver(console, ConsoleBotID)
	if err := w.platform.RegisterDriver(ctx, driver); err != nil {
		s.log.Warnf("注册终端驱动失败: %v", err)
	}

	// stdin 读取无法被 context 打断，因此放在协程里跑：关停时只调用 Stop
	// 让循环退出，绝不阻塞优雅关停路径。
	w.runConsoleInBackground(ctx, console, s.log)
	s.register("console", noopStart, s.stopConsole)
	s.log.Info(i18n.T("console.enabled",
		"已启用终端输入，可输入普通消息或 /clear、/pm 等指令；输入 exit() 关闭终端输入"))
}

// stopConsole 注销终端驱动并结束读取循环（幂等）。
func (s *System) stopConsole(ctx context.Context) error {
	s.mu.Lock()
	console := s.console
	s.console = nil
	s.mu.Unlock()
	if console == nil && s.Wiring == nil {
		return nil
	}
	if console != nil {
		console.Stop()
	}
	if s.Wiring != nil && s.Wiring.platform != nil {
		s.Wiring.platform.UnregisterDriver(ctx, ConsoleDriverID)
		s.Wiring.platform.SendRoutes().Unbind(platformio.MustRouteKey(ConsolePlatform, "", ""), ConsoleDriverID)
	}
	return nil
}

// runConsoleInBackground 在协程里跑读取循环：stdin 读取不可中断，
// 因此关停时只依赖 ctx 取消让循环自行退出（不阻塞关停路径）。
func (w *wiring) runConsoleInBackground(ctx context.Context, console *Console, log *logger.Logger) {
	go func() {
		// 兜底：goroutine 里未捕获的 panic 会直接终止整个进程。
		// 控制台循环会分发用户命令，panic 的可能性不为零。
		defer func() {
			if r := recover(); r != nil {
				log.Errorf("终端控制台 panic: %v", r)
			}
		}()
		if err := console.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Warnf("终端控制台退出: %v", err)
		}
	}()
}
