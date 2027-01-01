package wzai

// 本文件移植 src/maisaka/runtime.py 的 RuntimeFactory 与 Runtime 导出入口。
//
// Heartflow 通过 RuntimeFactory 创建会话级运行时；Runtime 持有推理引擎、
// 触发调度器、引用计数器、子代理任务管理器，并通过 SetSender/SetMemory/SetLLM
// 接收跨模块依赖。

import (
	stdcontext "context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maibot/maibot/internal/agent"
	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/chat/replyer"
	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/computer"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/memory/provider"
	"github.com/maibot/maibot/internal/memory/sessionsearch"
	"github.com/maibot/maibot/internal/skills"
	"github.com/maibot/maibot/internal/visibility"
	wzaiCtx "github.com/maibot/maibot/internal/wzai/context"
	"github.com/maibot/maibot/internal/wzai/quote"
	"github.com/maibot/maibot/internal/wzai/subagent"
	"github.com/maibot/maibot/internal/wzai/tools"
	"github.com/maibot/maibot/internal/wzai/trigger"
)

// AgentState 对应 Python runtime 的运行状态。
type AgentState string

const (
	StateRunning AgentState = "running"
	StateWait    AgentState = "wait"
	StateStop    AgentState = "stop"
)

// MaxInternalRounds 单次内部循环最大轮数，对应 MAX_INTERNAL_ROUNDS。
const MaxInternalRounds = 16

// MaxRetainedMessageCacheSize 保留的原始消息缓存上限。
const MaxRetainedMessageCacheSize = 200

// RuntimeOptions 控制运行时创建参数。
type RuntimeOptions struct {
	SessionID string
	// AgentID is the control-plane agent owning this session (0 = legacy /
	// single-agent mode). Used for per-agent sandbox target selection and
	// operator permission scoping.
	AgentID        uint
	SessionName    string
	IsGroupChat    bool
	Platform       string
	AccountID      string
	GroupID        string
	UserID         string
	BotNickname    string
	MaxContextSize int
	// CompactionSummaryMaxChars 限制压缩摘要长度（0 表示用默认 2000）。
	CompactionSummaryMaxChars int
	// ContextLength 是模型的上下文窗口（token）。
	//
	// >0 时按 token 占用触发上下文压缩（对齐 Hermes）；
	// 0 时回退到按消息条数触发。
	ContextLength int
	// MaxOutputTokens 是单次回复的输出预留（token）。
	//
	// 有效输入窗口 = ContextLength - MaxOutputTokens（对齐 Hermes）。
	MaxOutputTokens int
	// DeferTools 是显式 deferred 工具名单：
	//   - nil（未配置）= 内置默认；
	//   - []         = 不把内置工具放入 deferred 目录（MCP/插件默认语义不变）；
	//   - ["note_add"] = 把指定内置工具从 prompt 移到 tool_search 目录。
	// 由 app 层从 tools.tool_search.defer 注入；桥接工具在配置层已移除。
	DeferTools []string
	// ToolSearch 是 tools.tool_search 运行时配置（enabled/limit/listing）。
	// nil 表示完全未配置，运行时使用内置默认。
	ToolSearch *tools.ToolSearchOptions
}

// Runtime 是会话级别的 wzai 运行时，对应 MaisakaHeartFlowChatting。
//
// Heartflow 通过 RuntimeFactory 创建实例，调用 Start 启动主循环，
// EnqueueMessage 投递新消息，Stop 优雅关停。
// 跨模块依赖通过 SetSender / SetMemory / SetLLM 注入。
type Runtime struct {
	opts      RuntimeOptions
	log       *logger.Logger
	logPrefix string

	// agentConfig 是当前 Agent 配置（planner_enabled / planner_sessions / ACP 连接配置）。
	agentConfig config.AgentConfig
	// externalPlannerGenerator 可注入外接 Planner 生成函数；nil 时使用 agent.GeneratePlannerResponse。
	externalPlannerGenerator ExternalPlannerGenerator
	// plannerSnapshot 保存最近一次成功外接 Planner 请求前缀，供回复补充器/滚动摘要复用。
	plannerSnapshot *agent.ACPPlannerSnapshot

	mu         sync.RWMutex
	running    bool
	agentState AgentState
	cancel     stdcontext.CancelFunc

	// 依赖（可后注入）
	sender contracts.Sender
	// dispatcher 守住回复的发送决策：同一条来源消息**只回一次**、
	// 会话关停后**不再发**（避免僵尸回复与错误风暴）。
	// 规则实现在 internal/chat/replyer 里（那边有测试钉住），这里只做适配。
	dispatcher *replyer.ReplyDispatcher
	memory     contracts.MemoryStore
	llm        *llm.Manager
	// memoryRecall 是启发式记忆召回函数：把长期记忆（A_Memorix）+ 笔记
	// 检索成可注入 prompt 的文本列表。由 app 层组装后通过
	// SetMemoryRecall 注入；为 nil 时推理循环跳过记忆注入。
	memoryRecall MemoryRecallFunc
	// memoryProvider 是可插拔记忆提供方（Hermes MemoryProvider 移植）。
	// 注入后优先走其 Prefetch 快路径；memoryRecall 保留为回退。
	memoryProvider provider.Provider
	// lastAssistantReply 是本轮助手输出（回合结束时交给 SyncTurn 落库）。
	lastAssistantReply string
	// lastUserText 是本轮用户输入（同上）。
	lastUserText string
	// notes 是笔记访问接口（note_* 工具用），可后注入。
	notes tools.NotesAccess
	// skills 是技能系统接口（skill_* 工具用），可后注入。
	skills tools.SkillsAccess
	// subAgentRunner 是子代理执行器（subagent 工具用），可后注入。
	subAgentRunner tools.SubAgentRunner
	// backgroundSubagent 是**后台委派开关**（feature flag）。
	//
	// 默认 false ⇒ subagent 保持**同步**行为（跑完才回结论），不改变既有语义；
	// 打开后 subagent 改为「登记任务 → 立即返回任务 id」，结论在任务
	// 结束时通过延迟队列在下轮出现（对应 Hermes 的后台委派）。
	backgroundSubagent bool
	// sessionSearch 是跨会话历史消息检索器（session_search 工具用），可后注入。
	sessionSearch *sessionsearch.Searcher
	// skillCurator 记录工具序列并提示沉淀技能（技能自改进闭环），可后注入。
	skillCurator *skills.Curator
	// discretionGuard 是发言前的守嘴检查器（可后注入）。
	discretionGuard *DiscretionGuard
	// reviewRunner 是复盘执行器（独立审查子代理，可后注入）。
	reviewRunner ReviewRunner
	// selfReviewRunner 是回合后自我复盘执行器（可后注入）。
	selfReviewRunner SelfReviewRunner
	// preparedCompactor 是后台预压缩管理器（Hermes prepared_compaction 对齐）。
	preparedCompactor *PreparedCompactor
	// lastSelfReviewAt 是上次自我复盘的时间（间隔闸门）。
	lastSelfReviewAt time.Time
	// skillConsolidator 是自动技能整合器（可后注入）。
	skillConsolidator SkillConsolidator
	// lastConsolidateAt 是上次自动整合的时间（间隔闸门）。
	lastConsolidateAt time.Time
	// computerTools 是电脑沙盒工具表（run_command 等），可后注入。
	computerTools map[string]contractsTool
	// agentTools 是**外接 Agent** 工具表（agent_talk / agent_status /
	// agent_chats / agent_recent），可后注入。
	//
	// ⚠️ 这些工具以前**从来没有进过模型的工具清单** ✗✗ ——
	// `internal/agent` 的 `AgentToolProvider.RegisterTools` **只在测试里被调用** ✓
	// ⇒ 外接 Agent 的子进程起来了、工具写好了，**但模型永远看不到它们** ✗
	// ⇒ 整个 ACP 特性对模型而言**完全不存在** ✗✗。
	// ⇒ 现在由 app 层注入 ✓（见 `SetAgentTools` ✓）。
	agentTools map[string]contractsTool
	// turnBusy 标记是否正有推理轮在跑（聊天与干活解耦的关键：
	// 推理在独立 goroutine，消息泵永不阻塞）。
	turnBusy atomic.Bool
	// triggers 是主动触发器接口（reminder_* 工具用），可后注入。
	triggers       TriggerAccess
	triggerSession string
	// authzPolicy 是权限判定器（可后注入；nil 时跳过检查）。
	authzPolicy *authz.Policy
	// approver 是命令审批门（可后注入；nil 时跳过内容审批）。
	// 与 authzPolicy 分工：Policy 判"能不能用这个工具"，
	// approver 判"这条具体命令是否安全"（对应 Hermes approval gate）。
	approver authz.CommandApprover
	// mcpBridge 是 MCP 工具桥接（可后注入；nil 时不暴露任何 MCP 工具）。
	//
	// MCP 工具来自**第三方进程**，因此它们走的是独立于 authz.Policy 的
	// 信任闸门（见 mcp_bridge.go）。nil 表示没有接入 MCP 服务。
	mcpBridge *MCPBridge
	// readTrackingReset 在**上下文压缩**后重置沙盒的「读去重」记账（可后注入；nil = 跳过）。
	//
	// ⚠️ **为什么压缩后必须重置** ✓：压缩会把先前读到的**正文**从上下文里挤掉 ✓
	// ⇒ 之后若再回「文件没变 ⇒ 只需回摘要」✓，
	// 模型会去引用**它已经看不到**的内容 ✗✗ ⇒ 必须让它重新拿到全文 ✓。
	//
	// ⚠️ **只能在「历史真的被替换」之后调** ✓ ——
	// `compactHistoryIfNeeded` **每轮都跑** ✓ ⇒ 在入口重置会让去重**永远不生效** ✗。
	readTrackingReset func()
	// toolRegistry 是 deferred 工具注册表，保存当前会话最新的 MCP/插件目录快照。
	// nil 或空目录都不暴露 tool_search/tool_call；来源热卸载后对象可以保留，
	// 但其中的旧声明必须清空，不能把“注册表存在”误当成“仍有工具可调用”。
	toolRegistry *tools.ToolRegistry
	// forwardMessageLookup 是原始消息持久化回查入口（由 app 层接入当前会话消息库）。
	forwardMessageLookup ForwardMessageLookup
	// toolSearchOptions 是 tools.tool_search 的归一化运行时配置。
	toolSearchOptions tools.ToolSearchOptions
	// principal 是本会话当前的主体身份（随最近入站消息更新）。
	principalMu sync.RWMutex
	principal   authz.Principal
	// modelOverride 是当前会话的请求级模型覆盖（群级模型），nil 表示沿用配置。
	modelOverride *llm.ModelOverride
	// sandboxTarget 是当前会话的群级 sandbox_target 覆盖（空表示不覆盖，
	// 按工具参数 > 群级覆盖 > Agent 默认 > 唯一目标 > 本地 的顺序选择）。
	sandboxTarget string
	// canonicalUserID 是当前会话的 canonical wzai 账号键（IM 身份合并后跨平台共享）。
	canonicalUserID string
	// 群级人格/风格/记忆开关（来自控制面 group_settings）。
	groupPersonality    string
	groupReplyStyle     string
	groupMemoryDisabled bool

	// 内部状态
	chatHistory      []wzaiCtx.Message
	messageCache     []*message.SessionMessage
	lastProcessedIdx int
	quoteCounter     *quote.Counter
	scheduler        *trigger.Scheduler
	subagentTasks    *SubAgentTaskManager
	toolResultStore  *ToolResultStore
	reasoningEngine  *ReasoningEngine
	turnScheduled    atomic.Bool
	consecutiveWait  int
	consecutiveIdle  int

	// pendingToolResults 是延迟注入队列：本轮的工具/子代理结果先入队，
	// 下一轮开始时合并成一条 "[上一轮工具结果]" 系统消息进入历史。
	// 绝不中途追加——保护 prompt 缓存与上下文稳定（见 deferred_results.go）。
	pendingToolResults []pendingToolResult
	// executionGuard state (AmritaCore cookie guard 思路).
	leakGuardEnabled bool
	leakCanary       string
	// interactionInbox 保存回合运行中收到的补充输入（AmritaCore InteractionInbox 思路）。
	interactionInbox *turnInteractionInbox
	// droppedToolResults 记录因队列上限被丢弃的结果条数。
	droppedToolResults atomic.Int64

	// 消息队列
	msgQueue  chan *message.SessionMessage
	turnQueue chan turnSignal
}

type turnSignal struct {
	kind string // "message" | "timeout" | "proactive"
}

// RuntimeFactory 是创建运行时的工厂函数签名。
//
// Heartflow 通过此类型创建每个会话的 Runtime。
type RuntimeFactory func(opts RuntimeOptions) *Runtime

// NewRuntime 创建一个会话级运行时。
//
// 对应 Python 的 MaisakaHeartFlowChatting.__init__（剥离了 chat_manager 依赖）。
func NewRuntime(opts RuntimeOptions) *Runtime {
	if opts.MaxContextSize <= 0 {
		opts.MaxContextSize = 30
	}
	sessionName := opts.SessionName
	if sessionName == "" {
		sessionName = opts.SessionID
	}
	rt := &Runtime{
		opts:              opts,
		log:               logger.Get("wzai.runtime"),
		logPrefix:         fmt.Sprintf("[%s]", sessionName),
		agentState:        StateStop,
		chatHistory:       []wzaiCtx.Message{},
		messageCache:      []*message.SessionMessage{},
		quoteCounter:      quote.NewCounter(opts.SessionID),
		subagentTasks:     NewSubAgentTaskManager(),
		toolResultStore:   NewToolResultStore(),
		preparedCompactor: NewPreparedCompactor(),
		interactionInbox:  newTurnInteractionInbox(),
		leakGuardEnabled:  true,
		leakCanary:        newLeakCanary(),
		toolSearchOptions: normalizeRuntimeToolSearchOptions(opts.ToolSearch),
		msgQueue:          make(chan *message.SessionMessage, MaxRetainedMessageCacheSize),
		turnQueue:         make(chan turnSignal, 16),
	}
	rt.reasoningEngine = NewReasoningEngine(rt)
	rt.scheduler = trigger.NewScheduler(trigger.IdleBackoffConfig{}, nil)
	return rt
}

// DefaultFactory 是默认的运行时工厂。
var DefaultFactory RuntimeFactory = NewRuntime

// normalizeRuntimeToolSearchOptions 区分 RuntimeOptions.ToolSearch 的 nil 与显式值。
func normalizeRuntimeToolSearchOptions(options *tools.ToolSearchOptions) tools.ToolSearchOptions {
	if options == nil {
		return tools.DefaultToolSearchOptions()
	}
	return tools.NormalizeToolSearchOptions(*options)
}

// SetSender 注入发送器。
func (rt *Runtime) SetSender(sender contracts.Sender) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.sender = sender
	// 发送器换了，投递器也要跟着换（它持有发送器的适配）。
	rt.dispatcher = newReplyDispatcher(sender)
}

// SetMemory 注入记忆存储。
func (rt *Runtime) SetMemory(memory contracts.MemoryStore) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.memory = memory
}

// SetLLM 注入模型管理器。
func (rt *Runtime) SetLLM(m *llm.Manager) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.llm = m
}

// SetModelOverride sets or clears the per-session request-level model override
// (group-scoped model configured in the control plane).
func (rt *Runtime) SetModelOverride(ov *llm.ModelOverride) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if ov == nil || ov.IsZero() {
		rt.modelOverride = nil
		return
	}
	cp := *ov
	rt.modelOverride = &cp
}

// ModelOverride returns a copy of the current session model override.
func (rt *Runtime) ModelOverride() *llm.ModelOverride {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.modelOverride == nil {
		return nil
	}
	cp := *rt.modelOverride
	return &cp
}

// SetSandboxTarget sets or clears the per-session group sandbox_target override.
func (rt *Runtime) SetSandboxTarget(target string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.sandboxTarget = strings.TrimSpace(target)
}

// SandboxTarget returns the current per-session group sandbox_target override.
func (rt *Runtime) SandboxTarget() string {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.sandboxTarget
}

// SetCanonicalUserID sets the canonical wzai account key for the current
// session (IM identity merge: cross-platform private memory ownership).
func (rt *Runtime) SetCanonicalUserID(id string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.canonicalUserID = strings.TrimSpace(id)
}

// SetGroupContext applies group-scoped personality/style/memory overrides.
func (rt *Runtime) SetGroupContext(personality, style string, memoryEnabled *bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.groupPersonality = strings.TrimSpace(personality)
	rt.groupReplyStyle = strings.TrimSpace(style)
	rt.groupMemoryDisabled = memoryEnabled != nil && !*memoryEnabled
}

// groupPromptExtra returns the group-scoped personality/style system block.
func (rt *Runtime) groupPromptExtra() string {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	lines := make([]string, 0, 2)
	if rt.groupPersonality != "" {
		lines = append(lines, "本群人设："+rt.groupPersonality)
	}
	if rt.groupReplyStyle != "" {
		lines = append(lines, "本群回复风格："+rt.groupReplyStyle)
	}
	return strings.Join(lines, "\n")
}

// groupMemoryDisabled reports whether group memory injection is disabled.
func (rt *Runtime) groupMemoryDisabledForGroup() bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.groupMemoryDisabled
}

// modelOverrideContext attaches the session model override (if any) to ctx.
func (rt *Runtime) modelOverrideContext(ctx stdcontext.Context) stdcontext.Context {
	if ctx == nil {
		ctx = stdcontext.Background()
	}
	if ov := rt.ModelOverride(); ov != nil {
		ctx = llm.WithModelOverride(ctx, *ov)
	}
	return ctx
}

// requestContext attaches the per-session model override, agent id and group
// sandbox target override to ctx. Values are copied from the runtime at call
// time so background goroutines capture the override belonging to their
// session and never read process-global mutable state.
func (rt *Runtime) requestContext(ctx stdcontext.Context) stdcontext.Context {
	if ctx == nil {
		ctx = stdcontext.Background()
	}
	if rt.opts.AgentID != 0 {
		ctx = computer.WithAgentID(ctx, rt.opts.AgentID)
	}
	if ov := rt.ModelOverride(); ov != nil {
		ctx = llm.WithModelOverride(ctx, *ov)
	}
	if target := rt.SandboxTarget(); target != "" {
		ctx = computer.WithGroupTarget(ctx, target)
	}
	return ctx
}

// MemoryRecallFunc 是启发式记忆召回函数签名。
// query 是最近消息拼接，limit 是召回条数；返回可直接注入 prompt 的文本行。
// MemoryRecallItem 是一条召回的记忆/笔记。
//
// 守嘴机制（两轴模型）：Content 是 agent 知道的内容，
// Quotable=false 表示“心里知道，但当前场合不能说”。
type MemoryRecallItem struct {
	// Content 是记忆内容。
	Content string
	// Quotable 表示当前场合能否直接说出来（false = 知道但不可引用）。
	Quotable bool
	// Own 表示这条内容属于当前说话人（“这是你自己的私事”）。
	//
	// 群里被本人问起时，可以确认“我们私下聊过”（本人就在场，不算泄密）；
	// 但内容本身仍不能说。归属别人的内容则连提都不能提。
	Own bool
}

// MemoryRecallFunc 是“正式召回”路径的注入函数。
//
// query 是召回查询词；limit 是最多返回条数。
// 返回的每一项都会以"- 内容"形式注入推理循环的系统提示，
// 不可引用的项会被加上明确标记（让模型知道但不要说）。
type MemoryRecallFunc func(ctx stdcontext.Context, query string, limit int) ([]MemoryRecallItem, error)

// SetMemoryRecall 注入记忆召回函数（长期记忆 + 笔记）。
func (rt *Runtime) SetMemoryRecall(fn MemoryRecallFunc) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.memoryRecall = fn
}

// SetMemoryProvider 注入记忆提供方（internal/memory/provider.Provider）。
//
// 注入后记忆注入优先走 provider.Prefetch 快路径（后台召回 + 缓存）；
// 旧 SetMemoryRecall 路径保留为回退，二者可同时存在、互不破坏。
func (rt *Runtime) SetMemoryProvider(p provider.Provider) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.memoryProvider = p
}

// MemoryProviderSnapshot 返回当前记忆提供方（可能为 nil）。
func (rt *Runtime) MemoryProviderSnapshot() provider.Provider {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.memoryProvider
}

// SetNotes 注入笔记访问接口。
func (rt *Runtime) SetNotes(n tools.NotesAccess) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.notes = n
}

// SetSkills 注入技能系统（skill_* 工具与提示词索引用）。
func (rt *Runtime) SetSkills(s tools.SkillsAccess) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.skills = s
}

// Skills 返回已注入的技能系统（可能为 nil）。
func (rt *Runtime) Skills() tools.SkillsAccess {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.skills
}

// SetSubAgentRunner 注入子代理执行器。
func (rt *Runtime) SetSubAgentRunner(runner tools.SubAgentRunner) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.subAgentRunner = runner
}

// SetBackgroundSubagent 打开/关闭**后台委派**（feature flag）。
//
// 默认关闭 ⇒ subagent 保持同步行为；打开后 subagent 立即返回任务 id，
// 结论在任务结束时通过延迟队列在下轮出现。
func (rt *Runtime) SetBackgroundSubagent(enabled bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.backgroundSubagent = enabled
}

// BackgroundSubagentEnabled 报告后台委派是否打开。
func (rt *Runtime) BackgroundSubagentEnabled() bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.backgroundSubagent
}

// SetSubAgentStallConfig 注入子代理的**停滞检测**配置（阈值 + 时钟）。
//
// 默认口径照抄 Hermes：闲置 450s / 工具内 1200s
// （reference/hermes-agent-main/tools/delegate_tool.py:107-113 ✓）。
//
// ⚠️ **阈值与时钟必须可注入** ✓：测试用短阈值 ⇒ 不真的等 450 秒 ✓。
func (rt *Runtime) SetSubAgentStallConfig(cfg subagent.StallConfig) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.subagentTasks.SetStallConfig(cfg)
}

// toolsAvailable 返回是否具备执行内置工具的最小条件。
func (rt *Runtime) toolsAvailable() bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.sender != nil
}

// toolOptions 返回暴露给 planner 的内置工具定义。
func (rt *Runtime) toolOptions() []llm.ToolOption {
	cfg := tools.CatalogConfig{
		UseNewSendLogic: true,
		PlannerSubagent: true,
		// 后台委派开关：跟着 runtime 的 feature flag 走。
		AdvancedSubAgent:     rt.BackgroundSubagentEnabled(),
		ToolResultCondense:   true,
		WebSearchEnabled:     false,
		MemoryQueryEnabled:   rt.memory != nil,
		PersonProfileEnabled: false,
		ImageMemoryEnabled:   false,
		EnableReplyAt:        true,
		GroupQuoteEnabled:    true,
		SessionSearchEnabled: rt.hasSessionSearch(),
	}
	rt.mu.RLock()
	notes := rt.notes
	skillsAccess := rt.skills
	rt.mu.RUnlock()

	availability := &tools.AvailabilityContext{SessionID: rt.opts.SessionID}
	// ⚠️ **按「action 阶段 + visible」过滤**（对应 tools.ActionToolSpecs 的口径 ✓）：
	// 之前这里传的是 nil ⇒ **VisibilityDeferred 的工具也进了 prompt** ——
	// 唯一被标为 deferred 的内置工具 `view_forward_message` 每轮都在清单里，
	// 与它自己的标记**自相矛盾** ✗（deferred 的含义就是「不直接进 prompt」✓）。
	stage := tools.StageAction
	visibility := tools.VisibilityVisible
	entries := tools.FilterEntries(tools.AllEntries(cfg), cfg, &stage, &visibility, availability)
	// 显式 defer 名单会同时改变两个面：选中的核心工具不进 prompt，而是进目录。
	deferConfigured, deferSelected := builtinDeferSelection(rt.opts.DeferTools)
	// deferred 目录同步：MCP 工具默认**不进 prompt**，只作为可检索目录 ✓。
	// 必须在读 toolRegistry **之前**做 —— 有 deferred 来源才有注册表，
	// `tool_search` / `tool_call` 也才该出现在清单里 ✓。
	// enabled=off 时整个 deferred 面关闭：不刷新目录，也不暴露桥梁工具。
	toolSearch := rt.toolSearchOptions
	if toolSearch.Enabled {
		rt.syncDeferredCatalog(stdcontext.Background())
	}
	rt.mu.RLock()
	toolRegistry := rt.toolRegistry
	rt.mu.RUnlock()
	hasDeferredTools := toolSearch.Enabled && toolRegistry != nil && toolRegistry.Len() > 0
	specs := make([]llm.ToolOption, 0, len(entries))
	for _, entry := range entries {
		if deferConfigured {
			if _, explicitlyDeferred := deferSelected[entry.Name]; explicitlyDeferred {
				continue
			}
		}
		// ⚠️ `tool_search` / `tool_call` 依赖非空 deferred 目录；
		// 来源热卸载后注册表对象可能还在，但已经没有任何可检索/调用的目标，
		// 此时继续暴露桥梁工具只会诱导模型空转。
		if (entry.Name == "tool_search" || entry.Name == "tool_call") && !hasDeferredTools {
			continue
		}
		// 笔记工具只在注入了笔记能力时暴露。
		if strings.HasPrefix(entry.Name, "note_") && notes == nil {
			continue
		}
		// 技能工具只在注入了技能系统时暴露。
		if strings.HasPrefix(entry.Name, "skill_") && skillsAccess == nil {
			continue
		}
		spec := entry.Spec()
		tool := llm.ToolOption{Name: spec.Name, Description: spec.Description}
		if spec.Parameters != nil {
			tool.Parameters = spec.Parameters
		}
		specs = append(specs, tool)
	}
	return specs
}

// allToolOptions 返回全部暴露给 planner 的工具定义（内置 + 触发器 + 电脑）。
//
// 权限联动：admin 级工具（run_command/write_file 等）只对当前主体
// 角色为 admin 的会话暴露——低权限用户在工具清单里根本看不到，
// 从源头避免"模型尝试调用被拒"的空转。
func (rt *Runtime) allToolOptions() []llm.ToolOption {
	specs := rt.toolOptions()

	// 当前主体角色（决定 admin 工具可见性）。
	rt.principalMu.RLock()
	role := rt.principal.Role
	rt.principalMu.RUnlock()
	rt.mu.RLock()
	policy := rt.authzPolicy
	computer := rt.computerTools
	agentTools := rt.agentTools
	hasTriggers := rt.triggers != nil
	rt.mu.RUnlock()

	isAdmin := policy == nil || policy.ResolveRole(rolePrincipal(role)) >= authz.RoleAdmin
	if hasTriggers {
		specs = append(specs,
			llm.ToolOption{
				Name:        "reminder_set",
				Description: "设置一个定时触发器，到点你会被自动唤醒执行答应过的事。类型：once（一次性，指定时间）/ interval（每 N 秒）/ daily（每天 HH:MM）。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":          map[string]any{"type": "string", "description": "触发器短名，例如 拉取仓库。"},
						"instruction":   map[string]any{"type": "string", "description": "到点后要做的事，写给未来的自己看，要具体。"},
						"kind":          map[string]any{"type": "string", "enum": []string{"once", "interval", "daily"}, "description": "触发类型，默认 once。"},
						"run_at":        map[string]any{"type": "string", "description": "once 的时间，格式 2006-01-02 15:04。"},
						"every_seconds": map[string]any{"type": "integer", "description": "interval 的间隔秒数（>=60）。"},
						"daily_time":    map[string]any{"type": "string", "description": "daily 的时刻 HH:MM。"},
					},
					"required": []string{"instruction"},
				},
			},
			llm.ToolOption{
				Name:        "reminder_list",
				Description: "列出当前启用的触发器。",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			llm.ToolOption{
				Name:        "reminder_remove",
				Description: "停用一个触发器。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id": map[string]any{"type": "integer", "description": "触发器 id。"},
					},
					"required": []string{"id"},
				},
			})
	}

	// 电脑沙盒工具：仅 admin 角色会话可见（双重保险——低权限用户在
	// 工具清单里根本看不到，从源头避免"调用被拒"的空转；即便模型
	// 幻觉出工具名，executeBuiltinTool 的 authz.Check 也会拦截）。
	// 默认（policy 为 nil）不暴露：聊天 agent 只对话，干活走 subagent。
	if isAdmin {
		for name, tool := range computer {
			tool := tool
			specs = append(specs, llm.ToolOption{
				Name:        name,
				Description: tool.Description(),
				Parameters:  tool.Parameters(),
			})
		}
	}

	// 外接 Agent 工具（agent_talk / agent_status / agent_chats / agent_recent）。
	//
	// ⚠️ 这些工具以前**从来没有进过工具清单** ✗✗ ⇒ 外接 Agent 对模型不可见 ✗。
	// 可见性口径：与电脑沙盒一致 ⇒ **仅 admin 会话可见** ✓
	// （`agent_talk` 能把消息递进外部程序 ⇒ 不该对普通用户开放 ✓）。
	if isAdmin {
		for name, tool := range agentTools {
			tool := tool
			specs = append(specs, llm.ToolOption{
				Name:        name,
				Description: tool.Description(),
				Parameters:  tool.Parameters(),
			})
		}
	}

	// ⚠️ MCP 工具（第三方 MCP 服务器提供的工具）**不再直接进工具清单** ✓。
	//
	// 它们进的是 **deferred 可检索目录**（见 deferred_tools.go）：
	// 第三方服务器暴露的工具数量不可控，全部塞进工具定义块会把 prompt
	// 前缀撑大，而且每多一个工具就击穿一次缓存前缀。
	//
	// 模型改走两步：tool_search（找）→ tool_call（调）✓ ——
	// 工具定义块保持恒定，用到的工具才付代价。
	//
	// 与内置工具同名时以**先到者**为准（内置优先）：内置工具的行为是宿主
	// 自己保证的，不该被第三方服务器顶掉 —— 现在由 deferred 目录的
	// 名字去重与"内置优先"保证（见 mcp_bridge.go 的快照逻辑）。
	return specs
}

// existingToolNames 返回已有工具定义的名称集合（用于去重）。
func existingToolNames(specs []llm.ToolOption) map[string]struct{} {
	names := make(map[string]struct{}, len(specs))
	for _, spec := range specs {
		names[spec.Name] = struct{}{}
	}
	return names
}

// rolePrincipal 把 Role 包装为 Principal（可见性判定用）。
func rolePrincipal(role authz.Role) authz.Principal {
	return authz.Principal{Role: role}
}

// toolsPromptBlock 生成注入系统提示的工具使用说明。
func (rt *Runtime) toolsPromptBlock() string {
	var b strings.Builder
	b.WriteString("【可用工具】\n")
	b.WriteString("你会看到一组 tools 定义。每轮可以调用其中一个工具，或直接输出文字。\n")
	b.WriteString("- reply：向当前会话回复（参数 msg 是要发送的文本）。\n")
	b.WriteString("- wait：暂停一段时间再看消息。\n")
	b.WriteString("- stop：结束本轮循环。\n")
	b.WriteString("- query_memory：检索长期对话记忆。\n")
	b.WriteString("- note_add / note_search / note_manage：写/查/改你的长期笔记（用户偏好、约定、待办）。\n")
	b.WriteString("- send_emoji / show_emoji_list：发表情。\n")
	b.WriteString("- subagent：把需要执行的任务（跑命令、查资料、批量整理等）派给子代理。\n")
	if rt.skills != nil {
		b.WriteString("- skill_list / skill_view：查看并按「技能」（沉淀的操作规程）执行任务。\n")
	}
	b.WriteString("\n【职责分工——非常重要】\n")
	b.WriteString("你是聊天 agent，只负责对话：倾听、回应、陪伴。\n")
	b.WriteString("凡是需要实际执行的操作（运行命令、读写文件、拉仓库、批量处理），")
	b.WriteString("一律调用 subagent 把任务派出去，不要尝试亲自完成，也不要空口承诺已执行。\n")
	b.WriteString("子代理执行期间你可以继续和用户聊天，结果出来后会自动出现在你的上下文里。\n")
	b.WriteString("工具调用结果会以 tool 消息回传；需要回复时务必调用 reply。")
	if listing := rt.toolSearchListingBlock(); listing != "" {
		b.WriteString("\n\n")
		b.WriteString(listing)
	}
	return b.String()
}

// skillsPromptBlock 生成注入系统提示的技能索引块。
//
// 对应 Hermes 的 skill index（agent/skill_utils.py 的 SKILL_PROMPT_DESC_LIMIT）：
// 只放"名字 — 一行描述"，正文由 skill_view 按需加载（渐进式披露），
// 控制系统提示体积。最多 maxSkillsIndexEntries 条。
func (rt *Runtime) skillsPromptBlock() string {
	rt.mu.RLock()
	skillsAccess := rt.skills
	curator := rt.skillCurator
	rt.mu.RUnlock()

	var b strings.Builder
	if skillsAccess != nil {
		entries := skillsAccess.Available()
		if len(entries) > 0 {
			b.WriteString("【技能】\n")
			b.WriteString("下面是你已沉淀的技能（操作规程）。遇到匹配的任务时：\n")
			b.WriteString("1. 先调用 skill_view 读取完整内容，再严格按其中的步骤执行；\n")
			b.WriteString("2. 摸索出新的可复用流程后，用 skill_create 沉淀成技能；\n")
			b.WriteString("3. 执行中发现步骤有误或可优化，用 skill_update 回写经验。\n\n")
			for i, entry := range entries {
				if i >= maxSkillsIndexEntries {
					fmt.Fprintf(&b, "……另有 %d 个技能，可用 skill_list 查看。\n", len(entries)-maxSkillsIndexEntries)
					break
				}
				desc := clipPromptDescription(entry.Description, 60)
				if desc == "" {
					desc = "（无描述）"
				}
				if entry.Category != "" {
					fmt.Fprintf(&b, "- [%s] %s — %s\n", entry.Category, entry.Name, desc)
				} else {
					fmt.Fprintf(&b, "- %s — %s\n", entry.Name, desc)
				}
			}
		}
	}

	// 技能自改进闭环：把重复出现的工具流程作为“可沉淀的候选”注入。
	// 每回合只注入一次（buildPlannerPrompt 每回合构建一次），不破坏前缀缓存。
	if curator != nil {
		if suggestion := curator.SuggestBlock(2, 3); suggestion != "" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(suggestion)
		}
	}
	return b.String()
}

// maxSkillsIndexEntries 是系统提示技能索引的最大条数。
const maxSkillsIndexEntries = 20

// clipPromptDescription 把描述截断到提示词索引的安全宽度（对齐 Hermes 的 60 字限制）。
func clipPromptDescription(desc string, limit int) string {
	runes := []rune(strings.TrimSpace(desc))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit-3]) + "..."
}

// SessionID 返回会话 ID。
func (rt *Runtime) SessionID() string { return rt.opts.SessionID }

// LogPrefix 返回日志前缀。
func (rt *Runtime) LogPrefix() string { return rt.logPrefix }

// IsGroupChat 返回是否群聊。
func (rt *Runtime) IsGroupChat() bool { return rt.opts.IsGroupChat }

// UserID 返回当前会话的对话对象 ID（私聊时是对方用户）。
func (rt *Runtime) UserID() string { return rt.opts.UserID }

// AgentState 返回当前运行状态。
func (rt *Runtime) AgentState() AgentState {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.agentState
}

// HistoryLength 返回当前会话上下文的**历史条数**。
//
// 用途：让「打断只停当前回合、**历史原样保留**」这件事**可被外部观测** ✓
// —— 测试与运维都能直接确认「`.stop` 没把历史清掉」。
func (rt *Runtime) HistoryLength() int {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return len(rt.chatHistory)
}

// CachedMessageCount 返回本运行时缓存的**入站消息条数**。
//
// 用途：让「会话是否还在」**可被外部观测** ✓ ——
// 运行时被销毁（/clear）⇒ 缓存与历史一起消失；
// 打断（.stop）⇒ 运行时与缓存原样保留 ✓。
func (rt *Runtime) CachedMessageCount() int {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return len(rt.messageCache)
}

// InterruptTurn 置位本会话的**回合级中断位**。
//
// 语义（对应 Hermes tools/interrupt.py 的 set_interrupt(True)）：
//   - 只影响**本会话** ⇒ 别的会话照常跑 ✓；
//   - **不清历史** —— 会话上下文原样保留 ✓（这是它与 `/clear` 的根本区别）；
//   - reason 是**用户可见**的中断原因；空串时用默认措辞。
//
// 置位后由推理引擎侧（reasoning_engine.go）在一个安全点检查并收尾当前回合。
func (rt *Runtime) InterruptTurn(reason string) {
	InterruptTurn(rt.opts.SessionID, reason)
	rt.log.Infof("%s 回合被打断: %s", rt.logPrefix, InterruptReason(rt.opts.SessionID))
}

// IsTurnActive 报告本会话当前是否有进行中（或已入队、待触发）的回合。
//
// 用途：宿主（例如 `.stop` 命令）先判断是否真的有回合可打断。
// 空闲时置位中断位没有意义 —— 下一个普通回合会在安全点②被这个陈旧中断位
// 直接吞掉，用户看到的是「发了一句莫名其妙没回应」。
func (rt *Runtime) IsTurnActive() bool {
	if rt == nil {
		return false
	}
	if rt.turnBusy.Load() {
		return true
	}
	return rt.pendingMessageCount() > 0
}

// IsInterrupted 返回本会话当前是否处于「已打断」状态。
//
// 推理引擎在关键路径上查询它：已打断 ⇒ 停止继续跑这一回合 ✓。
func (rt *Runtime) IsInterrupted() bool {
	return IsInterrupted(rt.opts.SessionID)
}

// InterruptReason 返回本会话的中断原因（未打断时返回空串）。
func (rt *Runtime) InterruptReason() string {
	return InterruptReason(rt.opts.SessionID)
}

// ClearInterrupt 清除本会话的中断位。
//
// 典型用途：一回合收尾后清位，让下一次消息从干净状态开始；
// 也用于「用户批准后重试」的场景（对齐 Hermes
// clear_current_thread_interrupt：给被批准的命令一个干净起点 ✓）。
//
// 注意：**清位不影响聊天历史** ✓。
func (rt *Runtime) ClearInterrupt() {
	ClearInterrupt(rt.opts.SessionID)
}

// InterruptAt 返回中断发生的时间（未打断时返回零值）。
func (rt *Runtime) InterruptAt() time.Time {
	return InterruptAt(rt.opts.SessionID)
}

// EnqueueMessage 投递一条新消息到运行时。
//
// 对应 Python 的 register_message。非阻塞；队列满时丢弃最旧消息。
func (rt *Runtime) EnqueueMessage(msg *message.SessionMessage) {
	if msg == nil || msg.SessionID != rt.opts.SessionID {
		return
	}
	select {
	case rt.msgQueue <- msg:
	default:
		// 队列满：丢弃最旧消息后重试。
		select {
		case <-rt.msgQueue:
		default:
		}
		// 重试必须是**非阻塞**的：运行时没启动（或已停止）时没人消费队列，
		// 阻塞发送会让调用方（通常是消息接收回调）永久卡死——
		// 文档承诺的"非阻塞"必须真的成立。
		select {
		case rt.msgQueue <- msg:
		default:
			// 仍然放不进去（并发生产者把位置抢走了）：直接丢弃这条消息，
			// 宁可少收一条，也不能卡住调用方。
			rt.log.Warnf("%s 消息队列已满且未启动，丢弃消息 %s", rt.logPrefix, msg.MessageID)
		}
	}
	rt.scheduleMessageTurn()
}

// Start 启动运行时主循环。
//
// 对应 Python 的 start。阻塞直到 ctx 取消或 Stop 被调用。
func (rt *Runtime) Start(ctx stdcontext.Context) error {
	rt.mu.Lock()
	if rt.running {
		rt.mu.Unlock()
		return nil
	}
	runCtx, cancel := stdcontext.WithCancel(ctx)
	rt.cancel = cancel
	rt.running = true
	rt.agentState = StateStop
	rt.mu.Unlock()

	rt.log.Infof("%s wzai 运行时已启动", rt.logPrefix)

	// 消息消费循环
	for {
		select {
		case <-runCtx.Done():
			return nil
		case msg := <-rt.msgQueue:
			rt.ingestMessage(runCtx, msg)
		case sig := <-rt.turnQueue:
			rt.scheduleTurnAsync(runCtx, sig)
		}
	}
}

// Stop 优雅关停运行时。
func (rt *Runtime) Stop() error {
	rt.mu.Lock()
	sessionID := rt.opts.SessionID
	dispatcher := rt.dispatcher
	rt.mu.Unlock()

	// 标记会话已关闭：关停后在途的回复任务不再发出去
	// （否则会出现「僵尸回复」和一次失败一次的错误风暴）。
	//
	// 注意：即使运行时**从未启动过**也必须做这件事 ——
	// 否则「没启动就 Stop」的路径会留下一个仍然能发消息的投递器。
	if dispatcher != nil {
		dispatcher.CloseSession(sessionID)
	}

	rt.mu.Lock()
	if !rt.running {
		rt.mu.Unlock()
		// 即使从未启动过也要清掉 MCP 授权：授权是**会话级**的，
		// 会话结束即失效，否则会话边界形同虚设。
		if bridge := rt.mcpBridgeSnapshot(); bridge != nil {
			bridge.ResetSession()
		}
		return nil
	}
	rt.running = false
	if rt.cancel != nil {
		rt.cancel()
	}
	rt.mu.Unlock()
	rt.subagentTasks.CancelAll()
	// MCP 工具授权随会话结束失效（会话级授权，不跨会话）。
	if bridge := rt.mcpBridgeSnapshot(); bridge != nil {
		bridge.ResetSession()
	}
	rt.log.Infof("%s wzai 运行时已停止", rt.logPrefix)
	return nil
}

// ingestMessage 入站消息处理：记录到缓存与引用计数器，触发调度。
//
// 回合运行期间收到的私聊/群聊提及消息会直接进入交互队列（InteractionInbox），
// 在下一个安全点注入当前回合；未被消费的部分会在回合结束后回收到消息缓存，
// 仍按正常调度流程处理，避免丢失。
func (rt *Runtime) ingestMessage(ctx stdcontext.Context, msg *message.SessionMessage) {
	if msg == nil {
		return
	}
	if rt.turnBusy.Load() && rt.shouldSteerActiveTurn(msg) {
		if text := sessionMessageSteeringText(msg); text != "" {
			if res := rt.offerInteractionWithMessage(text, "im", msg); res.Accepted {
				rt.mu.Lock()
				rt.recordQuoteCounterLocked(msg)
				rt.mu.Unlock()
				rt.log.Infof("%s 回合进行中，补充输入进入交互队列（%s）", rt.logPrefix, res.Input.ID)
				return
			}
		}
	}
	rt.mu.Lock()
	rt.messageCache = append(rt.messageCache, msg)
	if len(rt.messageCache) > MaxRetainedMessageCacheSize {
		// 保留最近的缓存。
		excess := len(rt.messageCache) - MaxRetainedMessageCacheSize
		rt.messageCache = rt.messageCache[excess:]
		if rt.lastProcessedIdx > excess {
			rt.lastProcessedIdx -= excess
		} else {
			rt.lastProcessedIdx = 0
		}
	}
	// 引用计数器记录
	rt.recordQuoteCounterLocked(msg)
	rt.mu.Unlock()

	rt.scheduleMessageTurn()
}

// recordQuoteCounterLocked 记录入站消息到引用计数器；调用方必须持有 rt.mu。
func (rt *Runtime) recordQuoteCounterLocked(msg *message.SessionMessage) {
	senderID := msg.MessageInfo.UserInfo.UserID
	var receivedAt *time.Time
	if msg.ReceivedAt != nil {
		t := *msg.ReceivedAt
		receivedAt = &t
	}
	rt.quoteCounter.Record(msg.MessageID, senderID, msg.Timestamp, receivedAt, msg.IsNotify)
}

func sessionMessageSteeringText(msg *message.SessionMessage) string {
	if msg == nil {
		return ""
	}
	if msg.ProcessedPlainText != nil {
		if text := strings.TrimSpace(*msg.ProcessedPlainText); text != "" {
			return text
		}
	}
	// 只有带实际消息内容（RawMessage 组件）时才回退到可见文本；
	// 完全空白的占位消息不应占用运行中交互队列，仍走正常缓存调度。
	if msg.RawMessage == nil || len(msg.RawMessage.Components) == 0 {
		return ""
	}
	return strings.TrimSpace(wzaiCtx.BuildSessionMessageVisibleText(msg, nil, true))
}

// scheduleMessageTurn 调度一次消息触发检查。
//
// turnScheduled 是原子标志：EnqueueMessage 可从任意 goroutine 调用，
// 无锁读写普通 bool 会产生数据竞争（-race 实测）。
func (rt *Runtime) scheduleMessageTurn() {
	if !rt.turnScheduled.CompareAndSwap(false, true) {
		return
	}
	go func() {
		rt.turnQueue <- turnSignal{kind: "message"}
	}()
}

// handleTurn 处理一次触发信号。
// scheduleTurnAsync 在独立 goroutine 中执行一轮推理。
//
// 消息泵保持响应：LLM 调用再慢也不阻塞后续消息入队。
// 同一会话同时只跑一个推理轮（busy 原子标志，避免并发写历史）；
// 忙碌时丢弃本次信号——消息已累积，空闲后的下一轮会一并处理。
func (rt *Runtime) scheduleTurnAsync(runCtx stdcontext.Context, sig turnSignal) {
	if !rt.turnBusy.CompareAndSwap(false, true) {
		rt.log.Debugf("%s 推理轮进行中，合并本轮信号", rt.logPrefix)
		// 当前轮结束后会由 defer 统一回收补充输入并重新调度待处理消息，
		// 这里清掉 turnScheduled，避免之后的 scheduleMessageTurn 被原子标志挡掉。
		rt.turnScheduled.Store(false)
		return
	}
	go func() {
		// 兜底 panic 恢复：推理轮跑在独立 goroutine 里，
		// 任何未捕获的 panic 都会**直接终止整个进程**——
		// 用户看到的是 bot 瞬间消失，而不是这一轮出错。
		// 推理是增强：一轮出错不能带走整个会话。
		defer func() {
			if r := recover(); r != nil {
				rt.log.Errorf("%s 推理轮 panic（已隔离，不影响会话）: %v", rt.logPrefix, r)
			}
		}()
		defer func() {
			rt.turnBusy.Store(false)
			// 回合结束后回收到未消费的运行中补充消息（带原始 SessionMessage），
			// 并调度回合期间累积的普通待处理消息。
			rt.reclaimSteeredMessages()
			if rt.pendingMessageCount() > 0 {
				rt.scheduleMessageTurn()
			}
		}()
		rt.handleTurn(runCtx, sig)
	}()
}

func (rt *Runtime) handleTurn(ctx stdcontext.Context, sig turnSignal) {
	rt.turnScheduled.Store(false)
	pending := rt.pendingMessageCount()
	if pending <= 0 {
		return
	}
	// 构造运行时快照交给调度器判定。
	snap := rt.buildSnapshot(pending)
	result := rt.scheduler.Evaluate(snap)
	rt.log.Infof("%s 回复调度 待处理=%d %s", rt.logPrefix, pending, result.Detail)
	if result.ShouldTrigger() {
		rt.runReasoningCycle(ctx)
	} else {
		// 本次触发没有真正进入推理（例如群聊未被唤起）：`.stop` 置位的中断位
		// 属于这一次触发，不能留给下一次真正触发的回合去吞掉。
		rt.ClearInterrupt()
	}
}

// buildSnapshot 构造调度器所需的运行时快照。
func (rt *Runtime) buildSnapshot(pendingCount int) trigger.RuntimeSnapshot {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	pendingMsgs := make([]trigger.PendingMessage, 0, pendingCount)
	for i := rt.lastProcessedIdx; i < len(rt.messageCache); i++ {
		msg := rt.messageCache[i]
		var receivedAt *float64
		if msg.ReceivedAt != nil {
			t := float64(msg.ReceivedAt.UnixNano()) / 1e9
			receivedAt = &t
		}
		text := ""
		if msg.ProcessedPlainText != nil {
			text = *msg.ProcessedPlainText
		}
		pendingMsgs = append(pendingMsgs, trigger.PendingMessage{
			MessageID:   msg.MessageID,
			Platform:    msg.Platform,
			UserID:      msg.MessageInfo.UserInfo.UserID,
			IsAt:        msg.IsAt,
			IsMentioned: msg.IsMentioned,
			IsNotify:    msg.IsNotify,
			ReceivedAt:  receivedAt,
			PlainText:   text,
		})
	}

	return trigger.RuntimeSnapshot{
		State:           trigger.AgentState(rt.agentState),
		IsGroupSession:  rt.opts.IsGroupChat,
		PendingMessages: pendingMsgs,
		HistoryStats:    trigger.HistoryStats{}, // 由 reasoning engine 填充
		FrequencySilent: false,
		ForcedTurn:      false,
		FocusActive:     false,
	}
}

// pendingMessageCount 返回待处理消息数。
func (rt *Runtime) pendingMessageCount() int {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return len(rt.messageCache) - rt.lastProcessedIdx
}

// runReasoningCycle 运行一次推理循环。
//
// 对应 Python 的 reasoning_engine.run_loop（精简版）。
func (rt *Runtime) runReasoningCycle(ctx stdcontext.Context) {
	rt.mu.Lock()
	if rt.agentState == StateRunning {
		rt.mu.Unlock()
		return
	}
	rt.agentState = StateRunning
	rt.mu.Unlock()

	// 注意：collectPendingMessages **自己会加锁**（rt.mu.Lock）。
	// 它必须在**释放 rt.mu 之后**调用 —— sync.RWMutex 不可重入，
	// 在持锁状态下调用它就是**自死锁**：
	// 推理轮会永远卡在这里，turnBusy 永远不会释放，
	// 这个会话从此**再也回不了话**（而进程还在，看起来只是"不理人"）。
	pending := rt.collectPendingMessages()

	defer func() {
		rt.mu.Lock()
		if rt.agentState == StateRunning {
			rt.agentState = StateStop
		}
		rt.mu.Unlock()
	}()

	if rt.llm == nil {
		rt.ClearInterrupt()
		rt.log.Warnf("%s 模型管理器未注入，跳过推理", rt.logPrefix)
		return
	}
	if rt.reasoningEngine == nil {
		rt.ClearInterrupt()
		rt.log.Warnf("%s 推理引擎未初始化", rt.logPrefix)
		return
	}
	err := rt.reasoningEngine.RunCycle(ctx, pending)
	if err != nil {
		rt.log.Errorf("%s 推理循环出错: %v", rt.logPrefix, err)
	}
	// 每轮结束后做上下文后处理 + 结构化压缩（Hermes turn_context_compaction 对齐）。
	rt.compactHistoryIfNeeded(ctx)
}

// collectPendingMessages 收集并标记已处理的待处理消息。
func (rt *Runtime) collectPendingMessages() []*message.SessionMessage {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	pending := make([]*message.SessionMessage, 0)
	for i := rt.lastProcessedIdx; i < len(rt.messageCache); i++ {
		pending = append(pending, rt.messageCache[i])
	}
	rt.lastProcessedIdx = len(rt.messageCache)
	return pending
}

// FindSourceMessageByID 按 message_id 查找原始消息，对应 find_source_message_by_id。
func (rt *Runtime) FindSourceMessageByID(messageID string) *message.SessionMessage {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	for _, msg := range rt.messageCache {
		if msg.MessageID == messageID {
			return msg
		}
	}
	return nil
}

// GetReplyQuoteContext 返回目标消息的引用上下文。
func (rt *Runtime) GetReplyQuoteContext(target *message.SessionMessage) *quote.Context {
	if target == nil {
		return nil
	}
	return rt.quoteCounter.Snapshot(target.MessageID, nil)
}

// ToolResultStore 返回工具结果暂存（供 tools.RuntimeContext 使用）。
func (rt *Runtime) ToolResultStore() *ToolResultStore { return rt.toolResultStore }

// SubAgentTasks 返回子代理任务管理器。
func (rt *Runtime) SubAgentTasks() *SubAgentTaskManager { return rt.subagentTasks }

// BuildToolRuntimeContext 构造内置工具运行时上下文。
func (rt *Runtime) BuildToolRuntimeContext() *tools.RuntimeContext {
	// deferred 目录同步：保证"搜得到"与"调得动"用的是同一份目录 ✓。
	// 快照通常已经是热的（toolOptions 里同步过一次）⇒ 这里基本是空转 ✓。
	// enabled=off 时保持桥梁上下文不可用，不再刷新目录。
	toolSearch := rt.toolSearchOptions
	if toolSearch.Enabled {
		rt.syncDeferredCatalog(stdcontext.Background())
	}
	rt.mu.RLock()
	sender, memory, notes, runner, skillsAccess := rt.sender, rt.memory, rt.notes, rt.subAgentRunner, rt.skills
	rt.mu.RUnlock()
	ctx := &tools.RuntimeContext{
		SessionID:       rt.opts.SessionID,
		Platform:        rt.opts.Platform,
		IsGroupChat:     rt.opts.IsGroupChat,
		BotNickname:     rt.opts.BotNickname,
		ToolResultStore: &toolResultStoreAdapter{store: rt.toolResultStore},
		ForwardMessages: rt,
	}
	rt.mu.RLock()
	toolRegistry := rt.toolRegistry
	rt.mu.RUnlock()
	if toolRegistry != nil && toolSearch.Enabled {
		ctx.ToolRegistry = toolRegistry
	}
	ctx.ToolSearch = toolSearch
	// deferred 工具的执行入口（tool_call 工具用）✓。
	// 走统一执行出口 ⇒ authz / 信任闸门 / 人工授权 / 脱敏全部沿用同一套口径 ✓。
	ctx.DeferredToolInvoker = rt
	if sender != nil {
		ctx.Sender = toolSenderAdapter{sender: sender}
	}
	if memory != nil {
		ctx.Memory = memoryToolAdapter{store: memory}
	}
	if notes != nil {
		ctx.Notes = notes
	}
	// 守嘴：记忆检索按当前场合过滤（群聊召回不到私聊记忆）。
	ctx.Audience = func() (visibility.Audience, bool) {
		// 守嘴：当前发言场合（含“当前说话人”，群里每条消息都会变）。
		return rt.CurrentAudience(), true
	}
	if runner != nil {
		ctx.SubAgentRunner = runner
	}
	// 后台委派：注入任务表句柄 + 开关 + 完成回灌回调。
	//
	// ⚠️ 开关默认 **false** ⇒ subagent 保持同步行为（既有语义不变）；
	// 只有配置里打开 advanced_sub_agent 时才走后台形态。
	ctx.SubAgentTasks = newSubAgentTaskHandle(rt.subagentTasks)
	ctx.BackgroundSubagent = rt.BackgroundSubagentEnabled()
	ctx.SubAgentResultSink = func(taskID, conclusion string) {
		rt.QueueSubagentResult(taskID, conclusion)
	}
	if skillsAccess != nil {
		ctx.Skills = skillsAccess
	}
	rt.mu.RLock()
	searcher := rt.sessionSearch
	rt.mu.RUnlock()
	if searcher != nil {
		ctx.SessionSearch = sessionSearchAdapter{searcher: searcher}
	}
	return ctx
}

// SetSessionSearch 注入跨会话历史检索器（session_search 工具）。
func (rt *Runtime) SetSessionSearch(searcher *sessionsearch.Searcher) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.sessionSearch = searcher
}

// hasSessionSearch 报告是否已注入跨会话检索器。
func (rt *Runtime) hasSessionSearch() bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.sessionSearch != nil
}

// CurrentAudience 返回“这次发言”的场合。
//
// UserID 的来源有讲究：
//   - 私聊：对话对象是固定的（opts.UserID）；
//   - 群聊：当前说话人会变（每条消息都刷新 principal），
//     所以用 principal.UserID——它才是“现在是谁在说话”。
//
// 归属判定（“这是你自己的私事”）依赖这个 UserID，填错会导致
// 群里把别人的私事当成本人的、或反之。
func (rt *Runtime) CurrentAudience() visibility.Audience {
	rt.mu.RLock()
	isGroup := rt.opts.IsGroupChat
	sessionID := rt.opts.SessionID
	userID := rt.opts.UserID
	canonical := rt.canonicalUserID
	rt.mu.RUnlock()

	if isGroup {
		rt.principalMu.RLock()
		speaker := rt.principal.UserID
		rt.principalMu.RUnlock()
		if speaker != "" {
			userID = speaker
		}
	}
	if canonical != "" {
		userID = canonical
	}
	return visibility.Audience{
		IsGroup:   isGroup,
		SessionID: sessionID,
		UserID:    userID,
	}
}

// StartReview 发起一次复盘（独立审查子代理复核最近的工作）。
//
// 对应 Hermes 的 /review。复盘结论通过延迟队列回到会话。
func (rt *Runtime) StartReview(ctx stdcontext.Context, focus string) (ReviewResult, error) {
	if rt == nil {
		return ReviewResult{}, fmt.Errorf("运行时未初始化")
	}
	if rt.reasoningEngine == nil {
		return ReviewResult{}, fmt.Errorf("推理引擎未初始化")
	}
	return rt.reasoningEngine.StartReview(ctx, focus)
}

// SetReviewRunner 注入复盘执行器（独立审查子代理）。
func (rt *Runtime) SetReviewRunner(runner ReviewRunner) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.reviewRunner = runner
}

// SetSelfReviewRunner 注入回合后自我复盘执行器。
func (rt *Runtime) SetSelfReviewRunner(runner SelfReviewRunner) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.selfReviewRunner = runner
}

// SetSkillConsolidator 注入自动技能整合器（自我复盘后触发）。
func (rt *Runtime) SetSkillConsolidator(consolidator SkillConsolidator) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.skillConsolidator = consolidator
}

// SetSkillCurator 注入技能沉淀候选记录器（技能自改进闭环）。
func (rt *Runtime) SetSkillCurator(curator *skills.Curator) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.skillCurator = curator
}

// SetDiscretionGuard 注入发言前守嘴检查器。
func (rt *Runtime) SetDiscretionGuard(guard *DiscretionGuard) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.discretionGuard = guard
}

// DiscretionGuard 返回守嘴检查器（可能为 nil）。
func (rt *Runtime) DiscretionGuard() *DiscretionGuard {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.discretionGuard
}

// observeToolSequence 记录一轮的工具序列并持久化候选表。
//
// 失败只记日志：候选发现是增强，不能影响对话主链路。
func (rt *Runtime) observeToolSequence(toolNames []string) {
	if len(toolNames) == 0 {
		return
	}
	rt.mu.RLock()
	curator := rt.skillCurator
	rt.mu.RUnlock()
	if curator == nil {
		return
	}
	before := curator.Len()
	curator.Observe(toolNames)
	if curator.Len() != before {
		if err := curator.Save(); err != nil {
			rt.log.Warnf("%s 保存技能候选失败: %v", rt.logPrefix, err)
		}
	}
}

// sessionSearchAdapter 把 sessionsearch.Searcher 适配为 tools.SessionSearchAccess。
type sessionSearchAdapter struct {
	searcher *sessionsearch.Searcher
}

// NewSessionSearchAccess 把跨会话检索器包装为工具层接口。
//
// 供宿主（app.wiring）在子代理等独立上下文里复用同一套检索能力。
func NewSessionSearchAccess(searcher *sessionsearch.Searcher) tools.SessionSearchAccess {
	return sessionSearchAdapter{searcher: searcher}
}

// SearchSessions 实现 tools.SessionSearchAccess。
func (a sessionSearchAdapter) SearchSessions(ctx stdcontext.Context, query string, limit, days int, excludeSessionID string, aud visibility.Audience) ([]tools.SessionSearchHit, error) {
	var since *time.Time
	if days > 0 {
		t := time.Now().AddDate(0, 0, -days)
		since = &t
	}
	hits, err := a.searcher.Search(ctx, query, sessionsearch.Options{
		Limit:            limit,
		ExcludeSessionID: excludeSessionID,
		Since:            since,
		Audience:         aud,
	})
	if err != nil {
		return nil, err
	}
	out := make([]tools.SessionSearchHit, 0, len(hits))
	for _, h := range hits {
		out = append(out, tools.SessionSearchHit{
			SessionID: h.SessionID,
			Platform:  h.Platform,
			UserName:  h.UserName,
			GroupName: h.GroupName,
			Text:      h.Text,
			Timestamp: h.Timestamp,
		})
	}
	return out, nil
}

// toolSenderAdapter 把 contracts.Sender 适配为 tools.Sender。
type toolSenderAdapter struct {
	sender contracts.Sender
}

// Send 实现 tools.Sender：把组件列表投递到平台。
func (a toolSenderAdapter) Send(ctx stdcontext.Context, sessionID string, components []any, setQuote bool, replyMessageID string) (string, error) {
	comps := make([]message.Component, 0, len(components))
	for _, c := range components {
		if comp, ok := c.(message.Component); ok {
			comps = append(comps, comp)
		}
	}
	opts := contracts.OutboundOptions{ReplyTo: replyMessageID}
	return a.sender.Send(ctx, sessionID, comps, opts)
}

// memoryToolAdapter 把 contracts.MemoryStore 适配为 tools.MemorySearch。
type memoryToolAdapter struct {
	store contracts.MemoryStore
}

// Search 实现 tools.MemorySearch。
func (a memoryToolAdapter) Search(ctx stdcontext.Context, query string, limit int, mode string, opts map[string]any) (tools.MemorySearchResult, error) {
	hits, err := a.store.Search(ctx, query, limit, opts)
	if err != nil {
		return tools.MemorySearchResult{Success: false, Error: err.Error()}, nil
	}
	out := tools.MemorySearchResult{Success: true}
	for _, hit := range hits {
		out.Hits = append(out.Hits, tools.MemoryHit{
			Content: hit.Content,
			Type:    hit.Source,
			Score:   hit.Score,
		})
	}
	return out, nil
}

// toolResultStoreAdapter 把 *ToolResultStore 适配为 tools.ToolResultStore 接口。
type toolResultStoreAdapter struct{ store *ToolResultStore }

func (a *toolResultStoreAdapter) Save(sessionID, toolName, content string) string {
	return a.store.Save(sessionID, toolName, content)
}
func (a *toolResultStoreAdapter) Get(sessionID, resultID string) (tools.StoredToolResult, bool) {
	r, ok := a.store.Get(sessionID, resultID)
	if !ok {
		return tools.StoredToolResult{}, false
	}
	return tools.StoredToolResult{
		ResultID:  r.ResultID,
		ToolName:  r.ToolName,
		Content:   r.Content,
		CreatedAt: float64(r.CreatedAt.UnixNano()) / 1e9,
	}, true
}
