package messagereceive

import (
	"context"
	"fmt"
	"strings"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/core"
)

// ChatBotDeps 是 ChatBot 依赖的跨模块协作接口。
//
// 对应 Python：ChatBot 在 bot.py 中通过延迟导入使用的各项服务。
// 任何字段可为 nil，对应分支会被跳过（便于测试与逐步接线）。
type ChatBotDeps struct {
	ChatManager      *ChatManager
	MessageProcessor *MessageProcessor
	MessageStore     MessageStore
	MemoryFlow       MemoryFlowHook
	FileIngest       FileIngestHook
	PersonRegistry   PersonRegistry
	CommandExecutor  CommandExecutor
	ClearContext     ClearContextHandler
	AdapterLifecycle AdapterLifecycleHandler
	RouteResolver    RouteResolver

	// BanWords / BanRegex 过滤器（由 chatutils.BanFilter 实现）。
	BanChecker func(text string) (banned bool, hit string, kind string)

	// OnMessagePreProcess / OnMessage 事件总线。
	EventBus *core.EventBus
}

// ChatBot 是聊天机器人入口协调器。
//
// 对应 Python：src/chat/message_receive/bot.py 的 ChatBot。
type ChatBot struct {
	deps    ChatBotDeps
	log     *logger.Logger
	started bool
}

// NewChatBot 创建聊天机器人入口。
func NewChatBot(deps ChatBotDeps) *ChatBot {
	if deps.RouteResolver == nil {
		deps.RouteResolver = DefaultRouteResolver{}
	}
	return &ChatBot{deps: deps, log: logger.Get("chat")}
}

// MessageProcess 处理统一格式的入站消息字典。
//
// 对应 Python：ChatBot.message_process。这里接受已构造好的 SessionMessage，
// 省略 MessageBase.from_dict 的反序列化（由 platformio 层负责）。
func (b *ChatBot) MessageProcess(ctx context.Context, message *datamodel.SessionMessage) {
	if message == nil {
		return
	}
	if message.ReceivedAt == nil {
		now := time.Now()
		message.ReceivedAt = &now
	}
	if err := b.ReceiveMessage(ctx, message); err != nil {
		b.log.Errorf("预处理消息失败: %v", err)
	}
}

// ReceiveMessage 处理单条入站会话消息。
//
// 对应 Python：ChatBot.receive_message。完整链路：
//  1. 计算 session_id；
//  2. 处理图片压缩（由调用方在 platformio 层完成，这里只记日志）；
//  3. 触发 ON_MESSAGE_PRE_PROCESS 事件；
//  4. 处理通知消息；
//  5. 调用 MessageProcessor.process；
//  6. 触发 ON_MESSAGE 事件；
//  7. 过滤词/正则检查；
//  8. chat_manager.register_message + get_or_create_session；
//  9. 文件入库、适配器生命周期、/clear、命令分发；
//
// 10. 路由到心流处理器。
func (b *ChatBot) ReceiveMessage(ctx context.Context, message *datamodel.SessionMessage) error {
	if message == nil {
		return fmt.Errorf("消息为空")
	}
	if message.Platform == "" {
		return fmt.Errorf("消息缺少平台信息")
	}

	routeKey := b.deps.RouteResolver.ResolveMessage(message)
	groupID := ""
	if message.MessageInfo.GroupInfo != nil {
		groupID = message.MessageInfo.GroupInfo.GroupID
	}
	sessionID, err := datamodel.CalculateSessionID(
		message.Platform,
		message.MessageInfo.UserInfo.UserID,
		groupID,
		routeKey.AccountID,
		routeKey.Scope,
	)
	if err != nil {
		return fmt.Errorf("计算会话 ID 失败: %w", err)
	}
	message.SessionID = sessionID

	// 通知 ON_MESSAGE_PRE_PROCESS，允许拦截或改写消息。
	if b.deps.EventBus != nil {
		maiMessage := sessionMessageToMai(message)
		continueFlag, modified, err := b.deps.EventBus.Emit(ctx, core.EventOnMessagePreProcess, maiMessage)
		if err != nil {
			b.log.Warnf("ON_MESSAGE_PRE_PROCESS 事件执行异常: %v", err)
		}
		if !continueFlag {
			b.log.Infof("消息 %s 在预处理前被事件中止", message.MessageID)
			return nil
		}
		if modified != nil {
			applyMaiToSession(modified, message)
		}
	}

	// 处理通知类消息（戳一戳、撤回等）。
	if message.IsNotify {
		b.log.Debugf("通知消息: %s", message.DebugString())
	}

	// 处理消息内容，识别表情包等二进制数据并转化为文本描述。
	if b.deps.MessageProcessor != nil {
		opts := ProcessOptions{
			EnableHeavyMediaAnalysis: false,
			EnableVoiceTranscription: false,
		}
		if err := b.deps.MessageProcessor.Process(ctx, message, opts); err != nil {
			b.log.Errorf("处理消息内容失败: %v", err)
		}
	}

	// 通知 ON_MESSAGE。
	if b.deps.EventBus != nil {
		maiMessage := sessionMessageToMai(message)
		continueFlag, modified, err := b.deps.EventBus.Emit(ctx, core.EventOnMessage, maiMessage)
		if err != nil {
			b.log.Warnf("ON_MESSAGE 事件执行异常: %v", err)
		}
		if !continueFlag {
			b.log.Infof("消息 %s 在预处理后被事件中止", message.MessageID)
			return nil
		}
		if modified != nil && modified.ModifyFlags.PlainText {
			text := modified.PlainText
			message.ProcessedPlainText = &text
		}
	}

	text := ""
	if message.ProcessedPlainText != nil {
		text = *message.ProcessedPlainText
	}

	// 过滤词/正则检查（命令候选消息不检查）。
	if b.deps.BanChecker != nil && !b.isCommandCandidate(text) {
		if banned, hit, kind := b.deps.BanChecker(text); banned {
			chatName := "私聊"
			if message.MessageInfo.GroupInfo != nil {
				chatName = message.MessageInfo.GroupInfo.GroupName
			}
			nickname := message.MessageInfo.UserInfo.UserNickname
			b.log.Infof("[%s]%s:%s", chatName, nickname, text)
			switch kind {
			case "word":
				b.log.Infof("[过滤词识别]消息中含有%s，filtered", hit)
			case "regex":
				b.log.Infof("[正则表达式过滤]消息匹配到%s，filtered", hit)
			}
			return nil
		}
	}

	// 注册消息并确保会话存在。
	if b.deps.ChatManager != nil {
		if err := b.deps.ChatManager.RegisterMessage(ctx, message); err != nil {
			b.log.Errorf("注册消息失败: %v", err)
		}
		if _, err := b.deps.ChatManager.GetOrCreateSession(ctx,
			message.Platform, message.MessageInfo.UserInfo.UserID, groupID,
			routeKey.AccountID, routeKey.Scope); err != nil {
			b.log.Errorf("获取或创建会话失败: %v", err)
		}
	}

	// 文件入库。
	if b.deps.FileIngest != nil {
		if err := b.deps.FileIngest.Ingest(ctx, message); err != nil {
			b.log.Warnf("文件入库失败: %v", err)
		}
	}

	// 适配器生命周期指令（/offline、/online）。
	if b.deps.AdapterLifecycle != nil {
		handled, err := b.deps.AdapterLifecycle.HandleAdapterLifecycle(ctx, message)
		if err != nil {
			b.log.Errorf("处理适配器生命周期指令失败: %v", err)
		}
		if handled {
			return nil
		}
	}

	// 内置 /clear 指令。
	if b.deps.ClearContext != nil {
		handled, err := b.deps.ClearContext.HandleClearContext(ctx, message)
		if err != nil {
			b.log.Errorf("处理 /clear 指令失败: %v", err)
		}
		if handled {
			return nil
		}
	}

	// 命令处理。
	if b.deps.CommandExecutor != nil {
		result, err := b.processCommands(ctx, message)
		if err != nil {
			b.log.Errorf("处理命令时出错: %v", err)
		}
		if result.Handled && !result.ContinueProcess {
			b.log.Infof("命令处理完成，跳过后续消息处理: %s", result.Response)
			return nil
		}
	}

	// 存储消息到数据库。
	if b.deps.MessageStore != nil {
		if err := b.deps.MessageStore.Store(ctx, message); err != nil {
			b.log.Errorf("存储消息到数据库失败: %v", err)
		}
	}

	// 触发记忆流程。
	if b.deps.MemoryFlow != nil {
		if err := b.deps.MemoryFlow.OnIncomingMessage(ctx, message); err != nil {
			b.log.Warnf("记忆流程处理失败: %v", err)
		}
	}

	// 注册人物信息。
	if b.deps.PersonRegistry != nil {
		groupCardname := ""
		if message.MessageInfo.UserInfo.UserCardname != nil {
			groupCardname = *message.MessageInfo.UserInfo.UserCardname
		}
		if err := b.deps.PersonRegistry.Register(ctx,
			message.Platform, message.MessageInfo.UserInfo.UserID,
			message.MessageInfo.UserInfo.UserNickname, groupID, groupCardname); err != nil {
			b.log.Warnf("注册人物信息失败: %v", err)
		}
	}

	// 日志记录。
	b.logIncomingMessage(message)
	return nil
}

// commandDispatchResult 是命令分发的内部结果。
type commandDispatchResult struct {
	Handled         bool
	Response        string
	ContinueProcess bool
}

// processCommands 使用命令执行器分发命令。
//
// 对应 Python：ChatBot._process_commands 与 _handle_command_processing_result。
func (b *ChatBot) processCommands(ctx context.Context, message *datamodel.SessionMessage) (commandDispatchResult, error) {
	if message.ProcessedPlainText == nil || strings.TrimSpace(*message.ProcessedPlainText) == "" {
		return commandDispatchResult{ContinueProcess: true}, nil
	}
	match, ok := b.deps.CommandExecutor.FindCommand(*message.ProcessedPlainText)
	if !ok {
		return commandDispatchResult{ContinueProcess: true}, nil
	}
	message.IsCommand = true
	result, err := b.deps.CommandExecutor.Execute(ctx, match, message)
	if err != nil {
		return commandDispatchResult{
			Handled:         true,
			Response:        err.Error(),
			ContinueProcess: false,
		}, err
	}
	if message.MessageInfo.AdditionalConfig == nil {
		message.MessageInfo.AdditionalConfig = map[string]any{}
	}
	message.MessageInfo.AdditionalConfig["intercept_message_level"] = result.InterceptMessageLevel
	if result.Success {
		b.log.Infof("命令执行成功: %s (拦截等级: %d)", match.Name, result.InterceptMessageLevel)
	} else {
		b.log.Warnf("命令执行失败: %s - %s", match.Name, result.Response)
	}
	return commandDispatchResult{
		Handled:         true,
		Response:        result.Response,
		ContinueProcess: result.ContinueProcess,
	}, nil
}

// isCommandCandidate 判断消息是否会进入命令链。
//
// 对应 Python：ChatBot._is_command_candidate 的命令匹配部分（不含内置指令分支）。
func (b *ChatBot) isCommandCandidate(text string) bool {
	if b.deps.CommandExecutor == nil {
		return false
	}
	_, ok := b.deps.CommandExecutor.FindCommand(text)
	return ok
}

// logIncomingMessage 记录入站消息日志。
func (b *ChatBot) logIncomingMessage(message *datamodel.SessionMessage) {
	groupInfo := message.MessageInfo.GroupInfo
	chatName := "私聊"
	if groupInfo != nil {
		chatName = groupInfo.GroupName
	}
	nickname := message.MessageInfo.UserInfo.UserNickname
	text := ""
	if message.ProcessedPlainText != nil {
		text = *message.ProcessedPlainText
	}
	preview := strings.Join(strings.Fields(text), " ")
	if len([]rune(preview)) > 200 {
		preview = string([]rune(preview)[:200]) + "…（共" + itoa(len([]rune(text))) + "字，已截断）"
	}
	b.log.Infof("[%s] %s: %s", chatName, nickname, preview)
}

// EchoMessageProcess 处理消息回送 ID 对应关系。
//
// 对应 Python：ChatBot.echo_message_process。
func (b *ChatBot) EchoMessageProcess(ctx context.Context, raw map[string]any) {
	if b.deps.MessageStore == nil {
		return
	}
	content, _ := raw["content"].(map[string]any)
	if content == nil {
		return
	}
	if messageType, _ := content["type"].(string); messageType != "echo" {
		return
	}
	mmcID := strings.TrimSpace(fmt.Sprint(content["echo"]))
	actualID := strings.TrimSpace(fmt.Sprint(content["actual_id"]))
	if mmcID == "" || actualID == "" {
		return
	}
	updated, err := b.deps.MessageStore.UpdateMessageID(ctx, mmcID, actualID)
	if err != nil {
		b.log.Warnf("回送消息 ID 更新失败: %v", err)
		return
	}
	if updated {
		b.log.Debugf("收到回送消息ID: %s -> %s", mmcID, actualID)
		return
	}
	b.log.Debugf("收到回送消息 ID，但未找到可回填的本地消息: %s -> %s", mmcID, actualID)
}

// sessionMessageToMai 把 SessionMessage 转为事件总线使用的 MaiMessages。
func sessionMessageToMai(msg *datamodel.SessionMessage) *core.MaiMessages {
	mai := core.NewMaiMessages()
	mai.PlainText = ""
	if msg.ProcessedPlainText != nil {
		mai.PlainText = *msg.ProcessedPlainText
	}
	mai.IsGroupMessage = msg.IsGroup()
	mai.IsPrivateMessage = !msg.IsGroup()
	mai.MessageBaseInfo = map[string]any{
		"message_id":    msg.MessageID,
		"platform":      msg.Platform,
		"session_id":    msg.SessionID,
		"user_id":       msg.MessageInfo.UserInfo.UserID,
		"user_nickname": msg.MessageInfo.UserInfo.UserNickname,
	}
	if msg.MessageInfo.GroupInfo != nil {
		mai.MessageBaseInfo["group_id"] = msg.MessageInfo.GroupInfo.GroupID
		mai.MessageBaseInfo["group_name"] = msg.MessageInfo.GroupInfo.GroupName
	}
	if msg.RawMessage != nil {
		segs := make([]core.Seg, 0, len(msg.RawMessage.Components))
		for _, component := range msg.RawMessage.Components {
			if component == nil {
				continue
			}
			segs = append(segs, core.Seg{Type: component.FormatName(), Data: component.ToSeg().Data})
		}
		mai.MessageSegments = segs
	}
	return mai
}

// applyMaiToSession 把事件总线返回的修改回写到 SessionMessage。
func applyMaiToSession(mai *core.MaiMessages, msg *datamodel.SessionMessage) {
	if mai == nil || msg == nil {
		return
	}
	if mai.ModifyFlags.PlainText {
		text := mai.PlainText
		msg.ProcessedPlainText = &text
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
