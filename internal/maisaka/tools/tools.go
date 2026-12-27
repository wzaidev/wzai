// Package tools 移植 src/maisaka/builtin_tool，定义 Maisaka 内置工具的声明与执行。
//
// 对应 Python 文件：
//   - __init__.py：内置工具目录与可见性筛选
//   - provider.py：MaisakaBuiltinToolProvider
//   - context.py：BuiltinToolRuntimeContext（工具执行统一上下文与结果构造）
//   - reply.py / send_emoji.py / query_memory.py / query_image_memory.py /
//     query_person_profile.py / subagent.py / tool_search.py / wait.py / stop.py /
//     read_tool_result.py / view_forward_message.py / show_emoji_list.py
//
// 跨模块依赖（聊天发送、记忆检索、表情库、人物画像、插件 hook）通过本包定义的
// 接口接入，避免依赖 internal/chat、internal/services、internal/emoji 等包。
package tools

import (
	"github.com/maibot/maibot/internal/contracts"
)

// ToolStage 是工具所属阶段，对应 BuiltinToolStage。
type ToolStage string

const (
	StageAction ToolStage = "action"
	StageBoth   ToolStage = "both"
)

// ToolVisibility 是工具默认可见性，对应 BuiltinToolVisibility。
type ToolVisibility string

const (
	VisibilityVisible  ToolVisibility = "visible"
	VisibilityDeferred ToolVisibility = "deferred"
	VisibilityHidden   ToolVisibility = "hidden"
)

// ChatScope 是工具适用的聊天类型，对应 BuiltinToolChatScope。
type ChatScope string

const (
	ScopeAll     ChatScope = "all"
	ScopeGroup   ChatScope = "group"
	ScopePrivate ChatScope = "private"
)

// Spec 是工具声明，对应 Python 的 ToolSpec。
type Spec struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	Parameters   map[string]any `json:"parameters,omitempty"`
	Stage        ToolStage      `json:"-"`
	Visibility   ToolVisibility `json:"-"`
	ChatScope    ChatScope      `json:"-"`
	Enabled      bool           `json:"-"`
	ProviderName string         `json:"-"`
	ProviderType string         `json:"-"`
}

// AvailabilityContext 是工具可用性上下文，对应 ToolAvailabilityContext。
type AvailabilityContext struct {
	SessionID   string
	StreamID    string
	IsGroupChat *bool
	GroupID     string
	UserID      string
	Platform    string
	// Probe 是工具「**现在能不能调**」的探针（可选 ✓；对应 Hermes 的 check_fn）。
	//
	// 非 nil 时，工具必须**探针通过**才会进模型清单 ✓ ——
	// 否则缺凭据 / 缺二进制的工具会带着 schema 出现在 prompt 里，
	// 模型一调就 400，白烧一轮 ✗。
	//
	// 实现上建议用 `contracts.NewAvailabilityCache` 包装探针 ✓
	// （带 TTL 缓存与失败宽限 ✓ —— 探针可能很贵，不能每次都问 ✓）。
	Probe contracts.ToolAvailability
}

// Invocation 是一次工具调用请求，对应 ToolInvocation。
type Invocation struct {
	ToolName  string
	CallID    string
	Arguments map[string]any
	Reasoning string
}

// Result 是工具执行结果，对应 ToolExecutionResult。
type Result struct {
	ToolName          string
	Success           bool
	Content           string
	ErrorMessage      string
	StructuredContent map[string]any
	Metadata          map[string]any
	PostHistoryMsgs   []any // 追加到历史的消息（如 EmojiCandidateMessage）
}

// Handler 是工具执行函数签名。
type Handler func(ctx *RuntimeContext, inv Invocation) Result

// Entry 是内置工具目录项，对应 BuiltinToolEntry。
type Entry struct {
	Name       string
	Spec       func() Spec
	Handle     Handler
	Stage      ToolStage
	Visibility ToolVisibility
	ChatScope  ChatScope
}

// BuildSpec 生成带统一可见性元数据的工具声明。
func (e Entry) BuildSpec() Spec {
	spec := e.Spec()
	if spec.Stage == "" {
		spec.Stage = e.Stage
	}
	if spec.Visibility == "" {
		spec.Visibility = e.Visibility
	}
	if spec.ChatScope == "" {
		spec.ChatScope = e.ChatScope
	}
	if spec.ProviderName == "" {
		spec.ProviderName = "maisaka_builtin"
	}
	if spec.ProviderType == "" {
		spec.ProviderType = "builtin"
	}
	spec.Enabled = true
	return spec
}
