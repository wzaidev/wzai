package messagereceive

import (
	"context"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// ImageDescriptionProvider 提供图片描述。
//
// 对应 Python：image_manager.get_image_description。
type ImageDescriptionProvider interface {
	GetImageDescription(ctx context.Context, imageBytes []byte, waitForBuild bool) (string, error)
}

// EmojiDescriptionProvider 提供表情包描述。
//
// 对应 Python：emoji_manager.get_emoji_description。
type EmojiDescriptionProvider interface {
	GetEmojiDescription(ctx context.Context, emojiBytes []byte, waitForBuild bool) (string, error)
}

// VoiceTranscriptionProvider 提供语音转写。
//
// 对应 Python：utils_voice.get_voice_text。
type VoiceTranscriptionProvider interface {
	Transcribe(ctx context.Context, voiceBytes []byte) (string, error)
}

// ReplyResolver 解析回复引用消息。
//
// 对应 Python：process_reply_component 中的数据库查询分支。
type ReplyResolver interface {
	Resolve(ctx context.Context, messageID string) (string, datamodel.UserInfo, error)
}

// MessageStore 把消息持久化到数据库。
//
// 对应 Python：MessageUtils.store_message_to_db。
type MessageStore interface {
	Store(ctx context.Context, message *datamodel.SessionMessage) error
	UpdateMessageID(ctx context.Context, oldID, newID string) (bool, error)
}

// OutboundSender 把消息组件投递到对应平台。
//
// 对应 Python：uni_message_sender._send_message。
// 本包不依赖 platformio / services，调用方按需注入实现。
type OutboundSender interface {
	Send(ctx context.Context, sessionID string, components []datamodel.Component, opts OutboundOptions) (string, error)
}

// OutboundOptions 控制发送行为。
type OutboundOptions struct {
	ReplyTo           string
	SkipRateLimit     bool
	PlatformMessageID *string
}

// MemoryFlowHook 是入站消息触发的记忆流程钩子。
//
// 对应 Python：memory_automation_service.on_incoming_message。
type MemoryFlowHook interface {
	OnIncomingMessage(ctx context.Context, message *datamodel.SessionMessage) error
}

// FileIngestHook 是入站消息触发的文件入库钩子。
//
// 对应 Python：files.service.get_file_service().ingest。
type FileIngestHook interface {
	Ingest(ctx context.Context, message *datamodel.SessionMessage) error
}

// PersonRegistry 是人物信息注册接口。
//
// 对应 Python：Person.register_person。
type PersonRegistry interface {
	Register(ctx context.Context, platform, userID, nickname, groupID, groupCardname string) error
}

// CommandExecutor 执行命令并返回结果。
//
// 对应 Python：component_query_service.find_command_by_text 与命令执行器。
type CommandExecutor interface {
	FindCommand(text string) (CommandMatch, bool)
	Execute(ctx context.Context, match CommandMatch, message *datamodel.SessionMessage) (CommandResult, error)
}

// CommandMatch 描述一次命令匹配结果。
type CommandMatch struct {
	Name          string
	PluginID      string
	Permission    string
	MatchedGroups map[string]string
}

// CommandResult 是命令执行结果。
type CommandResult struct {
	Success               bool
	Response              string
	InterceptMessageLevel int
	ContinueProcess       bool
}

// ClearContextHandler 处理内置 /clear 命令。
//
// 对应 Python：bot._process_clear_context_command。
type ClearContextHandler interface {
	HandleClearContext(ctx context.Context, message *datamodel.SessionMessage) (handled bool, err error)
}

// AdapterLifecycleHandler 处理适配器上线/离线指令。
//
// 对应 Python：bot._process_adapter_lifecycle_command。
type AdapterLifecycleHandler interface {
	HandleAdapterLifecycle(ctx context.Context, message *datamodel.SessionMessage) (handled bool, err error)
}
