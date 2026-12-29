package app

// 本文件实现组装各子系统时需要的跨包适配器。

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/chat/heartflow"
	"github.com/maibot/maibot/internal/chat/imagesystem"
	"github.com/maibot/maibot/internal/chat/messagereceive"
	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/emoji"
	"github.com/maibot/maibot/internal/files"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/memory"
	"github.com/maibot/maibot/internal/person"
	"github.com/maibot/maibot/internal/platformio"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
	"github.com/maibot/maibot/internal/services/memoryflow"
	"github.com/maibot/maibot/internal/services/messageservice"
	sendservice "github.com/maibot/maibot/internal/services/send"
	"github.com/maibot/maibot/internal/wzai"
)

// ---- 事件与策略桥接 ----

// pluginEventBridge 把 core 事件桥接到插件运行时
// （对应 Python event_bus._bridge_to_ipc_runtime）。
type pluginEventBridge struct {
	mgr *pluginruntime.PluginRuntimeManager
}

// BridgeEvent 分发消息并返回插件侧修改。
func (b *pluginEventBridge) BridgeEvent(ctx context.Context, eventType string, msg map[string]any) (bool, map[string]any, error) {
	bridge := b.mgr.EventBridge()
	if bridge == nil {
		return true, nil, nil
	}
	res := bridge.DispatchEvent(ctx, eventType, msg, nil)
	if res == nil {
		return true, nil, nil
	}
	return res.Continue, res.ModifiedMessage, nil
}

// allowAllPolicy 默认允许创建心流运行时（策略拒绝发生在入站链路）。
type allowAllPolicy struct{}

// IsAllowed 永远允许。
func (allowAllPolicy) IsAllowed(ctx context.Context, sessionID string) (bool, error) {
	return true, nil
}

// ---- 发送链路 ----

// platformIOSender 把 services/send 的出站请求路由到平台 IO
// （对应 Python：uni_message_sender -> platform_io_manager.send_message）。
type platformIOSender struct {
	m *platformio.Manager
}

// Send 实现 send.PlatformSender。
func (p *platformIOSender) Send(ctx context.Context, sessionID string, components []datamodel.Component, opts contracts.OutboundOptions) (string, error) {
	return p.m.SendOutbound(ctx, sessionID, components, platformio.OutboundOptions{
		ReplyTo:           opts.ReplyTo,
		SkipRateLimit:     opts.SkipRateLimit,
		PlatformMessageID: opts.PlatformMessageID,
	})
}

// contractsSender 把 wzai 的 contracts.Sender 接到发送服务。
type contractsSender struct {
	svc *sendservice.Service
}

// Send 把消息组件逐条投递（文本/图片/表情分别走对应入口）。
//
// ⚠️ **多组件路径必须聚合分段进度**：
// 一条回复可能是「文本 + 图片」两个组件。文本成功、图片失败时：
//
//   - 只返回 error ⇒ 上层以为「整条都没发」⇒ 重发会**重复送达文本**
//     （用户看到两遍同样的文字 + 一张图）；
//   - 正确做法：报出「已经发出去了几段 / 共几段」，并把整条标记成
//     **failed_ambiguous**（部分送达 ⇒ 送达情况不确定 ⇒ **禁止整条重发**）。
//
// 口径对齐 Hermes：确定未投递才允许重发；部分投递 ⇒ 整条不可重发。
func (c *contractsSender) Send(ctx context.Context, sessionID string, components []datamodel.Component, opts contracts.OutboundOptions) (string, error) {
	if c.svc == nil {
		return "", fmt.Errorf("发送服务未初始化")
	}
	lastID := ""
	// 已成功发出的组件数（分段进度）。
	sent := 0
	// 总组件数（分段总数）。
	total := len(components)
	for _, comp := range components {
		sendOpts := sendservice.SendOptions{StreamID: sessionID, ReplyTo: opts.ReplyTo, Typing: true, ShowLog: true}
		var res *sendservice.SendResult
		var err error
		switch typed := comp.(type) {
		case *datamodel.TextComponent:
			res, err = c.svc.SendText(ctx, typed.Text, sendOpts)
		case *datamodel.ImageComponent:
			res, err = c.svc.SendImage(ctx, base64.StdEncoding.EncodeToString(typed.BinaryData), sendOpts)
		case *datamodel.EmojiComponent:
			res, err = c.svc.SendEmoji(ctx, base64.StdEncoding.EncodeToString(typed.BinaryData), sendOpts)
		default:
			text := comp.ToPlainText()
			if text == "" {
				continue
			}
			res, err = c.svc.SendText(ctx, text, sendOpts)
		}
		if err != nil {
			// 聚合分段进度：把这次失败翻译成"整条"的投递结果。
			outcome := aggregateComponentOutcome(res, err, sent, total)
			return lastID, &contracts.DeliveryError{Outcome: outcome, Err: err}
		}
		sent++
		if res != nil && res.PlatformMessageID != "" {
			lastID = res.PlatformMessageID
		}
	}
	return lastID, nil
}

// aggregateComponentOutcome 把"某个组件投递失败"翻译成"整条消息"的投递结果。
//
// 规则：
//
//   - **前组件已经发出去了**（sent > 0）⇒ 整条处于"半送达"状态
//     ⇒ Kind=failed_ambiguous、Retryable=false
//     （整条重发会**重复送达**已发出去的那些组件）；
//   - **一个都还没发出去**（sent == 0）⇒ 沿用底层错误的判定
//     （确定未送达 ⇒ 可以重发；可能已送达 ⇒ 禁止重发）。
func aggregateComponentOutcome(res *sendservice.SendResult, err error, sent, total int) contracts.DeliveryOutcome {
	// 优先用发送服务给出的结构化结果（它已经知道底层错误的性质）。
	var outcome contracts.DeliveryOutcome
	if res != nil && res.Outcome.Kind != "" {
		outcome = res.Outcome
	} else if classified, ok := contracts.DeliveryOutcomeOf(err); ok && classified.Kind != "" {
		outcome = classified
	} else {
		outcome = contracts.ClassifyDeliveryError(err)
	}

	// 补上分段进度。
	outcome.Segments = sent
	outcome.Total = total

	// ⚠️ **部分投递 ⇒ 整条不可重发**：重发会重复已送达的那些组件。
	if sent > 0 {
		outcome.Kind = contracts.DeliveryFailedAmbiguous
		outcome.Retryable = false
		if outcome.Reason == "" {
			outcome.Reason = "部分投递：前段已送达，整条不可重发"
		}
	}
	return outcome
}

// webuiChatSender 实现 WebUI 的 ChatSender（注入纯文本消息）。
type webuiChatSender struct {
	svc *sendservice.Service
}

// SendText 发送一条文本。
func (w webuiChatSender) SendText(ctx context.Context, sessionID, text string) (string, error) {
	res, err := w.svc.SendText(ctx, text, sendservice.SendOptions{StreamID: sessionID, ShowLog: true})
	if err != nil {
		return "", err
	}
	return res.PlatformMessageID, nil
}

// ---- 心流运行时适配 ----

// wzaiRuntimeAdapter 把 wzai.Runtime 适配为 heartflow.Runtime。
type wzaiRuntimeAdapter struct {
	rt *wzai.Runtime
}

// Start 启动运行时。
func (a *wzaiRuntimeAdapter) Start(ctx context.Context) error { return a.rt.Start(ctx) }

// Stop 停止运行时。
func (a *wzaiRuntimeAdapter) Stop(ctx context.Context) error { return a.rt.Stop() }

// RegisterMessage 把入站消息投递进运行时。
func (a *wzaiRuntimeAdapter) RegisterMessage(ctx context.Context, message any) error {
	msg, ok := message.(*datamodel.SessionMessage)
	if !ok {
		return fmt.Errorf("心流收到不支持的消息类型 %T", message)
	}
	a.rt.EnqueueMessage(msg)
	return nil
}

// AdjustTalkFrequency wzai 内部由触发门控制，这里仅记录。
func (a *wzaiRuntimeAdapter) AdjustTalkFrequency(frequency float64) {}

// ClearContext 清空上下文。
func (a *wzaiRuntimeAdapter) ClearContext(ctx context.Context) error { return nil }

var _ heartflow.Runtime = (*wzaiRuntimeAdapter)(nil)

// ---- 记忆链路 ----

// memoryFlowHook 适配 messagereceive.MemoryFlowHook。
type memoryFlowHook struct {
	flow *memoryflow.MemoryAutomationService
}

// OnIncomingMessage 把入站消息计入聊天总结写回队列。
func (h *memoryFlowHook) OnIncomingMessage(ctx context.Context, message *datamodel.SessionMessage) error {
	if h.flow == nil || message == nil {
		return nil
	}
	groupID := ""
	if message.MessageInfo.GroupInfo != nil {
		groupID = message.MessageInfo.GroupInfo.GroupID
	}
	// 后台摘要 worker 不能持有请求的取消/超时，但需要保留本次消息所在群的
	// 模型覆盖（只拷贝 override 值到全新 context，不跨会话共享）。
	summaryCtx := context.Background()
	if ov, ok := llm.ModelOverrideFrom(ctx); ok {
		summaryCtx = llm.WithModelOverride(summaryCtx, *ov)
	} else if ov := message.ModelOverride; ov != nil && (ov.Provider != "" || ov.BaseURL != "" || ov.Model != "" || ov.APIKey != "") {
		summaryCtx = llm.WithModelOverride(summaryCtx, llm.ModelOverride{
			Provider: ov.Provider, BaseURL: ov.BaseURL, Model: ov.Model, APIKey: ov.APIKey,
		})
	}
	h.flow.OnIncomingMessageWithContext(summaryCtx, message.SessionID, message.MessageInfo.UserInfo.UserID, groupID, message.Timestamp)
	return nil
}

// ingestor 是最小记忆写入接口。
type ingestor interface {
	Ingest(ctx context.Context, records []contracts.MemoryRecord) error
}

// memoryFlowKernel 把记忆内核适配成 memoryflow.MemoryKernel。
type memoryFlowKernel struct {
	kernel ingestor
}

// IngestSummary 写入聊天摘要（metadata.summary / metadata.content）。
func (k *memoryFlowKernel) IngestSummary(ctx context.Context, externalID, chatID string, metadata map[string]any) (bool, error) {
	if k.kernel == nil {
		return false, nil
	}
	record := contracts.MemoryRecord{
		SessionID: chatID,
		Content:   metaString(metadata, "summary", "content"),
		Timestamp: messageTime(metadata),
		Metadata:  metadata,
	}
	if err := k.kernel.Ingest(ctx, []contracts.MemoryRecord{record}); err != nil {
		return false, err
	}
	return true, nil
}

// IngestText 写入文本记忆。
func (k *memoryFlowKernel) IngestText(ctx context.Context, externalID, sourceType, text, chatID string, metadata map[string]any) (bool, error) {
	if k.kernel == nil {
		return false, nil
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["source_type"] = sourceType
	record := contracts.MemoryRecord{
		SessionID: chatID,
		Content:   text,
		Timestamp: messageTime(metadata),
		Metadata:  metadata,
	}
	if err := k.kernel.Ingest(ctx, []contracts.MemoryRecord{record}); err != nil {
		return false, err
	}
	return true, nil
}

func metaString(metadata map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := metadata[key]; ok {
			if s, isStr := v.(string); isStr {
				return s
			}
		}
	}
	return ""
}

func messageTime(metadata map[string]any) time.Time {
	if v, ok := metadata["timestamp"]; ok {
		if t, isTime := v.(time.Time); isTime {
			return t
		}
	}
	return time.Now()
}

// memoryServiceKernel 从 memory.Service 取出内核 ingestor。
func memoryServiceKernel(svc *memory.Service) ingestor {
	if svc == nil {
		return nil
	}
	return svc.Kernel()
}

// ---- 数据库适配 ----

// dbMessageStore 实现 messagereceive.MessageStore。
type dbMessageStore struct {
	gdb *gorm.DB
}

// Store 保存会话消息到 mai_messages。
func (s *dbMessageStore) Store(ctx context.Context, message *datamodel.SessionMessage) error {
	return messageservice.SaveMessage(ctx, message)
}

// UpdateMessageID 把内部消息 ID 替换为平台返回的 ID。
func (s *dbMessageStore) UpdateMessageID(ctx context.Context, oldID, newID string) (bool, error) {
	res := s.gdb.WithContext(ctx).Model(&db.Message{}).Where("message_id = ?", oldID).Update("message_id", newID)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// dbReplyResolver 实现 messagereceive.ReplyResolver。
type dbReplyResolver struct {
	gdb *gorm.DB
}

// Resolve 查询被回复消息文本与发送者。
func (r *dbReplyResolver) Resolve(ctx context.Context, messageID string) (string, datamodel.UserInfo, error) {
	var rec db.Message
	if err := r.gdb.WithContext(ctx).Where("message_id = ?", messageID).First(&rec).Error; err != nil {
		return "", datamodel.UserInfo{}, err
	}
	content := ""
	if rec.ProcessedPlainText != nil {
		content = *rec.ProcessedPlainText
	}
	return content, datamodel.UserInfo{
		UserID:       rec.UserID,
		UserNickname: rec.UserNickname,
		UserCardname: rec.UserCardname,
	}, nil
}

// fileIngestHook 把入站消息中的文件组件登记到文件服务。
type fileIngestHook struct {
	svc *files.Service
}

// Ingest 为消息中的文件/远程组件建立资产记录。
func (h *fileIngestHook) Ingest(ctx context.Context, message *datamodel.SessionMessage) error {
	if h.svc == nil || !h.svc.Enabled() || message == nil || message.RawMessage == nil {
		return nil
	}
	for _, comp := range message.RawMessage.Components {
		file, ok := comp.(*datamodel.FileComponent)
		if !ok {
			continue
		}
		source := map[string]any{}
		if file.URL != "" {
			source["url"] = file.URL
		}
		if _, err := h.svc.RegisterRemote(message.SessionID, message.MessageID, file.Name, file.MimeType, 0, source, ""); err != nil {
			return err
		}
	}
	return nil
}

// personRegistrar 实现 messagereceive.PersonRegistry。
type personRegistrar struct{}

// Register 注册消息发送者到人物信息表。
//
// person.RegisterPerson 失败时返回 nil（人物包把落库失败等一律变成 nil）。
// 以前这里把返回值直接丢掉、恒返回 nil —— 注册失败对上游完全不可见，
// 上层以为注册成功了。
func (p *personRegistrar) Register(ctx context.Context, platform, userID, nickname, groupID, groupCardname string) error {
	if person.RegisterPerson(ctx, platform, userID, nickname, groupID, groupCardname) == nil {
		return fmt.Errorf("注册人物失败: platform=%s user_id=%s", platform, userID)
	}
	return nil
}

// ---- 媒体描述适配 ----

// imageDescProvider 把 imagesystem.ImageManager 适配为端口接口。
type imageDescProvider struct {
	mgr *imagesystem.ImageManager
}

// GetImageDescription 返回图片描述。
func (p *imageDescProvider) GetImageDescription(ctx context.Context, imageBytes []byte, waitForBuild bool) (string, error) {
	hash := datamodel.HashBytes(imageBytes)
	return p.mgr.GetImageDescription(ctx, hash, imageBytes, waitForBuild)
}

// emojiDescProvider 把 emoji.Manager 适配为端口接口。
type emojiDescProvider struct {
	mgr *emoji.Manager
}

// GetEmojiDescription 返回表情描述。
func (p *emojiDescProvider) GetEmojiDescription(ctx context.Context, emojiBytes []byte, waitForBuild bool) (string, error) {
	hash := datamodel.HashBytes(emojiBytes)
	if rec := p.mgr.GetByHash(hash); rec != nil {
		return rec.Description, nil
	}
	return "", nil
}

// ---- VLM 客户端 ----

// vlmClient 用 llm.Manager 的 vlm 任务生成图片描述。
type vlmClient struct {
	mgr *llm.Manager
}

// GenerateImageDescription 实现 imagesystem.VLMClient。
func (v *vlmClient) GenerateImageDescription(ctx context.Context, imageBase64, imageFormat, promptText string) (string, error) {
	if v.mgr == nil {
		return "", fmt.Errorf("LLM 管理器未初始化")
	}
	req := &llm.ChatRequest{
		ReqCtx: ctx,
		Messages: []llm.ContentMessage{{
			Role: llm.RoleUser,
			Parts: []llm.Part{
				{Kind: llm.PartImage, Base64: imageBase64, MimeType: "image/" + imageFormat},
				{Kind: llm.PartText, Text: promptText},
			},
		}},
	}
	resp, _, err := v.mgr.Complete("vlm", req)
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

// vlmConfigProvider 判断 vlm 任务是否配置了模型。
type vlmConfigProvider struct {
	mgr *llm.Manager
}

// IsVLMTaskConfigured 实现 imagesystem.VLMConfigProvider。
func (p *vlmConfigProvider) IsVLMTaskConfigured() bool {
	if p.mgr == nil || p.mgr.Config() == nil {
		return false
	}
	return len(p.mgr.Config().Resolve("vlm")) > 0
}

// ---- 命令执行 ----

// pluginCommandExecutor 用插件运行时解析并执行命令。
type pluginCommandExecutor struct {
	mgr *pluginruntime.PluginRuntimeManager
}

// FindCommand 在插件注册表中匹配命令。
func (e *pluginCommandExecutor) FindCommand(text string) (messagereceive.CommandMatch, bool) {
	match := e.mgr.Registry().FindCommandByText(text, "")
	if match == nil || match.Entry == nil {
		return messagereceive.CommandMatch{}, false
	}
	entry := match.Entry
	return messagereceive.CommandMatch{
		Name:          entry.FullName,
		PluginID:      entry.PluginID,
		Permission:    permissionFromMetadata(entry),
		MatchedGroups: stringGroups(match.Groups),
	}, true
}

// Execute 调用插件命令组件。
func (e *pluginCommandExecutor) Execute(ctx context.Context, commandMatch messagereceive.CommandMatch, message *datamodel.SessionMessage) (messagereceive.CommandResult, error) {
	pluginID, shortName := splitFullName(commandMatch.Name, commandMatch.PluginID)
	payload := map[string]any{
		"command": commandMatch.Name,
		"groups":  commandMatch.MatchedGroups,
		"message": commandMessagePayload(message),
	}
	result, err := e.mgr.InvokeComponent(ctx, pluginID, shortName, payload, 30000)
	if err != nil {
		return messagereceive.CommandResult{Success: false, Response: err.Error()}, nil
	}
	return messagereceive.CommandResult{
		Success:               boolValue(result, "success"),
		Response:              stringValue(result, "response", "message"),
		InterceptMessageLevel: intValue(result, "intercept_message_level"),
		ContinueProcess:       boolDefault(result, "continue_process", true),
	}, nil
}
