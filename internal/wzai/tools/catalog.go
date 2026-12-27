package tools

import (
	"context"

	"github.com/maibot/maibot/internal/contracts"
)

// 本文件移植 src/maisaka/builtin_tool/__init__.py 的目录与筛选逻辑。

// CatalogConfig 控制内置工具目录的配置开关，对应 Python 中读取的多个配置字段。
type CatalogConfig struct {
	UseNewSendLogic      bool
	PlannerSubagent      bool
	AdvancedSubAgent     bool
	ToolResultCondense   bool
	WebSearchEnabled     bool
	MemoryQueryEnabled   bool
	PersonProfileEnabled bool
	ImageMemoryEnabled   bool
	EnableReplyAt        bool
	GroupQuoteEnabled    bool
	// SessionSearchEnabled 控制 session_search（跨会话检索）是否暴露。
	SessionSearchEnabled bool
}

// AllEntries 返回全部内置工具目录项，对应 BUILTIN_TOOL_ENTRIES。
func AllEntries(cfg CatalogConfig) []Entry {
	entries := []Entry{
		{Name: "wait", Spec: WaitSpec, Handle: HandleWait, Stage: StageBoth},
		{Name: "stop", Spec: StopSpec, Handle: HandleStop, Stage: StageAction},
		{Name: "reply", Spec: func() Spec { return ReplySpec(cfg.GroupQuoteEnabled, cfg.UseNewSendLogic) }, Handle: HandleReply, Stage: StageAction},
		{Name: "view_forward_message", Spec: ViewForwardMessageSpec, Handle: HandleViewForwardMessage, Stage: StageAction, Visibility: VisibilityDeferred},
		{Name: "query_memory", Spec: func() Spec { return QueryMemorySpec(cfg.MemoryQueryEnabled) }, Handle: HandleQueryMemory, Stage: StageAction},
		{Name: "note_add", Spec: NoteAddSpec, Handle: HandleNoteAdd, Stage: StageAction},
		{Name: "note_search", Spec: NoteSearchSpec, Handle: HandleNoteSearch, Stage: StageAction},
		{Name: "note_manage", Spec: NoteManageSpec, Handle: HandleNoteManage, Stage: StageAction},
		{Name: "session_search", Spec: SessionSearchSpec, Handle: HandleSessionSearch, Stage: StageAction},
		{Name: "query_image_memory", Spec: func() Spec { return QueryImageMemorySpec(cfg.ImageMemoryEnabled) }, Handle: HandleQueryImageMemory, Stage: StageAction},
		{Name: "query_person_profile", Spec: func() Spec { return QueryPersonProfileSpec(cfg.PersonProfileEnabled) }, Handle: HandleQueryPersonProfile, Stage: StageAction},
		{Name: "send_emoji", Spec: SendEmojiSpec, Handle: HandleSendEmoji, Stage: StageAction},
		{Name: "show_emoji_list", Spec: ShowEmojiListSpec, Handle: HandleShowEmojiList, Stage: StageAction},
		{Name: "tool_search", Spec: ToolSearchSpec, Handle: HandleToolSearch, Stage: StageAction},
		{Name: "tool_call", Spec: ToolCallSpec, Handle: HandleToolCall, Stage: StageAction},
		{Name: "subagent", Spec: func() Spec { return SubagentSpec(cfg.AdvancedSubAgent) }, Handle: HandleSubagent, Stage: StageAction},
		{Name: "subagent_status", Spec: SubagentStatusSpec, Handle: HandleSubagentStatus, Stage: StageAction},
		{Name: "subagent_stop", Spec: SubagentStopSpec, Handle: HandleSubagentStop, Stage: StageAction},
		{Name: "read_tool_result", Spec: ReadToolResultSpec, Handle: HandleReadToolResult, Stage: StageAction},
		{Name: "skill_list", Spec: SkillListSpec, Handle: HandleSkillList, Stage: StageAction},
		{Name: "skill_view", Spec: SkillViewSpec, Handle: HandleSkillView, Stage: StageAction},
		{Name: "skill_create", Spec: SkillCreateSpec, Handle: HandleSkillCreate, Stage: StageAction},
		{Name: "skill_update", Spec: SkillUpdateSpec, Handle: HandleSkillUpdate, Stage: StageAction},
		{Name: "skill_delete", Spec: SkillDeleteSpec, Handle: HandleSkillDelete, Stage: StageAction},
	}
	return entries
}

// IsEnabledByConfig 根据全局配置判断内置工具是否应暴露。
//
// 对应 Python 的 _is_builtin_tool_enabled_by_config。
func IsEnabledByConfig(name string, cfg CatalogConfig) bool {
	switch name {
	case "show_emoji_list":
		return cfg.UseNewSendLogic
	case "send_emoji":
		return !cfg.UseNewSendLogic
	case "subagent":
		return cfg.PlannerSubagent
	case "subagent_status", "subagent_stop":
		return cfg.PlannerSubagent && cfg.AdvancedSubAgent
	case "read_tool_result":
		return cfg.ToolResultCondense || cfg.WebSearchEnabled
	case "session_search":
		return cfg.SessionSearchEnabled
	default:
		return true
	}
}

// IsAvailable 判断内置工具是否适用于当前聊天。
func IsAvailable(entry Entry, ctx AvailabilityContext) bool {
	switch entry.ChatScope {
	case ScopeGroup:
		if ctx.IsGroupChat == nil || !*ctx.IsGroupChat {
			return false
		}
	case ScopePrivate:
		if ctx.IsGroupChat == nil || *ctx.IsGroupChat {
			return false
		}
	}
	// 可达性探针（可选 ✓）：回答「现在能不能调」——
	// 与「谁有权调」（authz ✓）、「声明合不合法」（ValidateSpec ✓）是三件事 ✓。
	// 可用性探针可能属于会话/配置域；把 AvailabilityContext.SessionID 作为
	// scope 传入，避免同进程另一个会话的缓存结论污染本会话。
	probeCtx := context.Background()
	if ctx.SessionID != "" {
		probeCtx = contracts.WithAvailabilityScope(probeCtx, ctx.SessionID)
	}
	if ctx.Probe != nil && !ctx.Probe.Available(probeCtx, entry.Name) {
		return false
	}
	return true
}

// effectiveVisibility 返回工具的**有效**可见性：未声明（零值空串）视为 **visible**。
//
// ⚠️ 这是一个**零值陷阱**：`ToolVisibility` 是字符串类型，
// 它的零值是 `""` 而不是 `VisibilityVisible` ——
// 而工具目录里绝大多数条目**没有显式声明** Visibility ⇒
// 直接拿 `VisibilityVisible` 去比，会把它们**全部**滤掉 ✗
// （症状：工具清单变成**空的** ✗，模型一个工具都看不到）。
//
// 统一在这里归一 ⇒ 目录、过滤器、`ActionToolSpecs` 三处口径一致 ✓。
func effectiveVisibility(v ToolVisibility) ToolVisibility {
	if v == "" {
		return VisibilityVisible
	}
	return v
}

// FilterEntries 按阶段、可见性、配置与可用性筛选内置工具目录项。
//
// 对应 Python 的 _get_builtin_tool_entries。
func FilterEntries(entries []Entry, cfg CatalogConfig, stage *ToolStage, visibility *ToolVisibility, ctx *AvailabilityContext) []Entry {
	out := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		if !IsEnabledByConfig(entry.Name, cfg) {
			continue
		}
		if stage != nil && entry.Stage != *stage && entry.Stage != StageBoth {
			continue
		}
		if visibility != nil && effectiveVisibility(entry.Visibility) != *visibility {
			continue
		}
		if ctx != nil && !IsAvailable(entry, *ctx) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// AllSpecs 获取全部（启用且可见）内置工具声明。
func AllSpecs(cfg CatalogConfig, ctx *AvailabilityContext) []Spec {
	entries := FilterEntries(AllEntries(cfg), cfg, nil, nil, ctx)
	out := make([]Spec, 0, len(entries))
	for _, entry := range entries {
		spec := entry.BuildSpec()
		if spec.Enabled {
			out = append(out, spec)
		}
	}
	return out
}

// ActionToolSpecs 获取默认暴露给模型层的（action 阶段、visible）工具定义。
func ActionToolSpecs(cfg CatalogConfig, ctx *AvailabilityContext) []Spec {
	stage := StageAction
	vis := VisibilityVisible
	entries := FilterEntries(AllEntries(cfg), cfg, &stage, &vis, ctx)
	out := make([]Spec, 0, len(entries))
	for _, entry := range entries {
		spec := entry.BuildSpec()
		if spec.Enabled {
			out = append(out, spec)
		}
	}
	return out
}

// IsBuiltinToolInActionStage 判断工具是否属于 Action Loop 阶段。
func IsBuiltinToolInActionStage(spec Spec) bool {
	return spec.Stage == StageAction || spec.Stage == StageBoth
}

// GetBuiltinToolVisibility 读取工具声明里的可见性。
func GetBuiltinToolVisibility(spec Spec) ToolVisibility {
	if spec.Visibility == "" {
		return VisibilityVisible
	}
	return spec.Visibility
}

// HandlerMap 构建工具名到处理器的映射。
func HandlerMap(ctx *RuntimeContext, cfg CatalogConfig) map[string]func(Invocation) Result {
	entries := AllEntries(cfg)
	out := make(map[string]func(Invocation) Result, len(entries))
	for _, entry := range entries {
		e := entry
		out[e.Name] = func(inv Invocation) Result { return e.Handle(ctx, inv) }
	}
	return out
}
