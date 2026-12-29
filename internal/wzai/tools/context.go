package tools

// 本文件移植 src/maisaka/builtin_tool/context.py 的 BuiltinToolRuntimeContext。
//
// 为拆分后的内置工具提供统一运行时能力：结果构造、参数清洗、附件解析。
// 真实的发送、记忆、表情加载通过接口注入，避免循环依赖。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/visibility"
)

// RuntimeContext 为内置工具提供统一运行时能力，对应 BuiltinToolRuntimeContext。
//
// 它持有一组能力接口（发送、记忆、表情、人物画像、插件 hook），由 runtime 注入。
// 工具通过 RuntimeContext 访问这些能力，而不直接 import chat/services 等包。
type RuntimeContext struct {
	SessionID   string
	Platform    string
	IsGroupChat bool
	BotUserID   string
	BotNickname string

	// RunCtx 是本次工具执行的上文（由统一执行出口按次注入）。
	//
	// 需要把取消 / 超时传导给下游的处理器（例如同步 subagent）使用它。
	// nil 表示没有注入（直接调用 Handle* 的测试/调用方）⇒ 按 Background 处理。
	RunCtx context.Context

	// 能力接口（均可为 nil，工具按需检查）
	Sender        Sender              // 发送消息组件到平台
	Memory        MemorySearch        // 长期记忆检索
	Notes         NotesAccess         // 长期笔记读写（note_* 工具）
	ImageMemory   ImageMemorySearch   // 图片记忆检索
	PersonProfile PersonProfileLookup // 人物画像查询
	Emoji         EmojiLookup         // 表情包加载
	Hooks         HookInvoker         // 插件 hook
	ToolRegistry  DeferredToolSearch  // deferred tools 搜索与发现
	// ToolSearch 是 deferred 检索运行时配置（enabled/limit/listing）。
	ToolSearch ToolSearchOptions
	// ForwardMessages 从本会话运行时历史展开合并转发（view_forward_message 用）。
	ForwardMessages ForwardMessageViewer
	// DeferredToolInvoker 是 deferred 工具的执行入口（tool_call 工具用）。
	//
	// 为 nil 时 `tool_call` 无法执行 —— 此时它也不该出现在模型清单里
	// （给模型一个必然失败的工具，它会反复试、白烧轮次）。
	DeferredToolInvoker DeferredToolInvoker
	SubAgentRunner      SubAgentRunner // 子代理运行
	// SubAgentTasks 是后台子代理任务表句柄（nil 表示只有同步子代理）。
	//
	// 非 nil 且开启后台模式时，subagent 工具改为「登记任务 → 立即返回
	// 任务 id」，结论在任务结束时通过延迟队列在下轮出现。
	SubAgentTasks SubAgentTaskHandle
	// BackgroundSubagent 是**后台委派开关**（feature flag）。
	//
	// 默认 false ⇒ subagent 保持**同步**行为（跑完才回结论），不改变既有语义；
	// 打开后且 SubAgentTasks 非 nil 时，subagent 改为「登记任务 → 立即返回
	// 任务 id」，结论在任务结束时通过延迟队列在下轮出现。
	BackgroundSubagent bool
	// SubAgentResultSink 是后台子代理完成时的回调（把结论送进延迟队列）。
	//
	// 为 nil 时后台任务跑完不会回灌结论（结论只留在任务状态里，可经
	// subagent_status 查询）。
	SubAgentResultSink func(taskID, conclusion string)
	ToolResultStore    ToolResultStore     // 被整理的工具原始结果暂存
	Skills             SkillsAccess        // 技能系统（skill_* 工具）
	SessionSearch      SessionSearchAccess // 跨会话历史消息检索（session_search 工具）
	// Audience 返回当前发言场合（守嘴机制）。
	//
	// 群聊场合必须过滤掉 private 可见域的内容；私聊场合只放行本会话的
	// 私密内容。为 nil 时工具层按“只看 public”处理（最保守）。
	Audience func() (visibility.Audience, bool)
}

// SessionSearchAccess 是跨会话历史消息检索接口（session_search 工具用）。
//
// 由 wzai 运行时适配 internal/memory/sessionsearch，工具层不直接依赖数据库。
type SessionSearchAccess interface {
	// SearchSessions 检索历史消息。days<=0 表示不限时间；
	// excludeSessionID 非空时排除该会话（通常是当前会话）；
	// aud 描述当前发言场合（群聊场合会排除私聊来源的消息）。
	SearchSessions(ctx context.Context, query string, limit, days int, excludeSessionID string, aud visibility.Audience) ([]SessionSearchHit, error)
}

// SessionSearchHit 是一条跨会话命中。
type SessionSearchHit struct {
	SessionID string
	Platform  string
	UserName  string
	GroupName string
	Text      string
	Timestamp time.Time
}

// NotesAccess 是长期笔记的读写接口（note_* 工具用）。
type NotesAccess interface {
	// Add 写入笔记，返回 ID。
	Add(ctx context.Context, kind, content, tags string, importance int) (uint, error)
	// Update 更新笔记；返回是否命中。
	Update(ctx context.Context, id uint, content, tags string, importance int) (bool, error)
	// Delete 归档笔记；返回是否命中。
	Delete(ctx context.Context, id uint) (bool, error)
	// List 列出笔记；kind/sessionID 为空表示不过滤。
	List(ctx context.Context, kind, sessionID, tags string, limit int) ([]NoteEntry, error)
	// Search 关键词检索笔记。
	Search(ctx context.Context, query string, limit int) ([]NoteEntry, error)
}

// NoteEntry 是工具层看到的笔记条目。
type NoteEntry struct {
	ID         uint
	Kind       string
	Content    string
	Tags       string
	Importance int
	UpdatedAt  string
}

// Sender 把消息组件投递到对应平台。
type Sender interface {
	Send(ctx context.Context, sessionID string, components []any, setQuote bool, replyMessageID string) (string, error)
}

// MemorySearch 是长期记忆检索接口（query_memory 工具用）。
type MemorySearch interface {
	Search(ctx context.Context, query string, limit int, mode string, opts map[string]any) (MemorySearchResult, error)
}

// MemorySearchResult 是记忆检索结果。
type MemorySearchResult struct {
	Success  bool
	Filtered bool
	Error    string
	Summary  string
	Hits     []MemoryHit
}

// MemoryHit 是一条记忆命中。
type MemoryHit struct {
	Content string
	Type    string
	Title   string
	Score   float64
	Source  string
}

// ImageMemorySearch 是图片记忆检索接口（query_image_memory 工具用）。
type ImageMemorySearch interface {
	Search(ctx context.Context, messageID, componentPath string, limit int) (ImageMemoryResult, error)
}

// ImageMemoryResult 是图片记忆检索结果。
type ImageMemoryResult struct {
	Success bool
	Error   string
	Hits    []ImageMemoryHit
}

// ImageMemoryHit 是一条图片记忆命中。
type ImageMemoryHit struct {
	MatchKind       string
	Similarity      float64
	Observations    []string
	RelatedMemories []string
}

// PersonProfileLookup 是人物画像查询接口（query_person_profile 工具用）。
type PersonProfileLookup interface {
	Query(ctx context.Context, personID, personName string, limit int) (PersonProfileResult, error)
}

// PersonProfileResult 是人物画像查询结果。
type PersonProfileResult struct {
	Success           bool
	Error             string
	PersonID          string
	PersonName        string
	ProfileText       string
	ProfileSource     string
	HasManualOverride bool
	FromCache         bool
}

// EmojiLookup 是表情包加载接口（send_emoji / show_emoji_list / reply.attach_emoji 用）。
type EmojiLookup interface {
	// Available 返回当前可用的表情包哈希列表。
	Available() []EmojiInfo
	// Load 按 hash 加载表情包字节。
	Load(hash string) ([]byte, error)
}

// EmojiInfo 是一个表情包的元信息。
type EmojiInfo struct {
	Hash        string
	Description string
	Path        string
}

// HookInvoker 是插件 hook 调用接口。
type HookInvoker interface {
	Invoke(ctx context.Context, hookName string, payload map[string]any) (map[string]any, error)
}

// DeferredToolSearch 是 deferred tools 搜索与发现接口（tool_search 工具用）。
type DeferredToolSearch interface {
	Search(query string, limit int) []Spec
	Discover(names []string) []string
	// Get 按名字取一个 deferred 工具声明。
	//
	// tool_call 用它确认"这个工具确实在目录里" —— 否则模型可以拿
	// tool_call 当成万能入口，绕过"先检索再调用"的语义。
	Get(name string) (Spec, bool)
}

// DeferredToolInvoker 是 deferred 工具的**执行入口**（tool_call 工具用）。
//
// 为什么必须有它：tool_search 只能"找到"工具，找到之后必须真的能调用 ——
// 否则就成了"工具从清单里消失 + 检索也调不到" = 功能净损失。
//
// 实现方是 wzai.Runtime：它把调用转交既有的统一执行出口
// （executeBuiltinTool），因此 authz 判定、信任闸门、人工授权、
// 错误回灌格式全部沿用同一套口径 ✓。
type DeferredToolInvoker interface {
	// InvokeDeferredTool 执行一个 deferred 工具，返回回灌给模型的文本。
	InvokeDeferredTool(ctx context.Context, name string, args map[string]any) string
}

// SubAgentRunner 是子代理运行接口（subagent 工具用）。
type SubAgentRunner interface {
	Run(ctx context.Context, task string, grantedTools []string) (SubAgentOutcome, error)
}

// SubAgentRunnerFunc 是 SubAgentRunner 的函数适配器。
type SubAgentRunnerFunc func(ctx context.Context, task string, grantedTools []string) (SubAgentOutcome, error)

// Run 实现 SubAgentRunner。
func (f SubAgentRunnerFunc) Run(ctx context.Context, task string, grantedTools []string) (SubAgentOutcome, error) {
	return f(ctx, task, grantedTools)
}

var _ SubAgentRunner = SubAgentRunnerFunc(nil)

// backgroundSubagentKey 是 ctx 里标记「本次子代理运行是后台形态」的键。
type backgroundSubagentKey struct{}

// WithBackgroundSubagent 把 ctx 标记为「后台子代理运行」并带上任务 id。
//
// 用途：宿主据此决定**要不要**把结论回灌进会话的延迟队列。
// 同步形态下结论已经作为工具结果直接回给模型了，再回灌一次就会让
// 同一条结论在下一轮**重复出现一次**（真 bug）。
func WithBackgroundSubagent(ctx context.Context, taskID string) context.Context {
	return context.WithValue(ctx, backgroundSubagentKey{}, taskID)
}

// BackgroundSubagentTaskID 返回 ctx 里的后台任务 id；同步形态返回 ""。
func BackgroundSubagentTaskID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	taskID, _ := ctx.Value(backgroundSubagentKey{}).(string)
	return taskID
}

// IsBackgroundSubagent 报告 ctx 是否是后台子代理运行。
func IsBackgroundSubagent(ctx context.Context) bool {
	return BackgroundSubagentTaskID(ctx) != ""
}

// SubAgentOutcome 是子代理一次完整运行的产出。
type SubAgentOutcome struct {
	Conclusion string
	ToolUsage  map[string]int
}

// SubAgentTaskStatus 是后台子代理任务的状态。
type SubAgentTaskStatus string

const (
	// SubAgentTaskRunning 表示任务仍在运行。
	SubAgentTaskRunning SubAgentTaskStatus = "running"
	// SubAgentTaskCompleted 表示任务正常跑完并给出了结论。
	SubAgentTaskCompleted SubAgentTaskStatus = "completed"
	// SubAgentTaskFailed 表示任务出错结束。
	SubAgentTaskFailed SubAgentTaskStatus = "failed"
	// SubAgentTaskStopped 表示任务被显式终止（取消）。
	SubAgentTaskStopped SubAgentTaskStatus = "stopped"
)

// SubAgentTaskInfo 是后台子代理任务的状态快照（供 subagent_status 回显）。
type SubAgentTaskInfo struct {
	TaskID       string
	Description  string
	Status       SubAgentTaskStatus
	Conclusion   string
	ErrorMessage string
	ToolUsage    map[string]int
	ElapsedSec   float64
}

// SubAgentTaskHandle 是后台子代理任务表的**最小接口**句柄。
//
// ⚠️ 这个接口刻意定义在 tools 包里、而不是让 tools 反向 import 父包
// wzai —— 那样会形成循环依赖（wzai → tools → wzai）。
// 父包用自己的 *SubAgentTaskManager 实现它即可。
//
// nil 表示没有后台委派能力：此时 subagent 工具保持**同步**行为。
type SubAgentTaskHandle interface {
	// Start 登记一个后台任务并立即返回（不阻塞调用方）。
	//
	// 返回值是任务 id；runner 在后台跑完后由 onFinished 回调通知。
	Start(ctx context.Context, taskID, description string, grantedTools []string, runner SubAgentRunner, onFinished func(taskID, conclusion string)) (string, error)
	// Get 按 id 取任务快照。
	Get(taskID string) (SubAgentTaskInfo, bool)
	// List 返回全部任务快照（按启动顺序）。
	List() []SubAgentTaskInfo
	// Stop 终止一个仍在运行的任务；不存在或已结束时返回 false。
	Stop(taskID string) bool
}

// ToolResultStore 是被整理的工具原始结果暂存接口（read_tool_result 工具用）。
type ToolResultStore interface {
	Save(sessionID, toolName, content string) string
	Get(sessionID, resultID string) (StoredToolResult, bool)
}

// StoredToolResult 是一条暂存的工具原始结果。
type StoredToolResult struct {
	ResultID  string
	ToolName  string
	Content   string
	CreatedAt float64
}

// ---- 结果构造（对应 BuiltinToolRuntimeContext 的静态方法）----

// BuildSuccess 构造统一工具成功结果。
func BuildSuccess(toolName, content string, structured map[string]any, metadata map[string]any) Result {
	return Result{
		ToolName:          toolName,
		Success:           true,
		Content:           content,
		StructuredContent: structured,
		Metadata:          metadata,
	}
}

// BuildFailure 构造统一工具失败结果。
func BuildFailure(toolName, errorMessage string, structured map[string]any, metadata map[string]any) Result {
	return Result{
		ToolName:          toolName,
		Success:           false,
		ErrorMessage:      errorMessage,
		StructuredContent: structured,
		Metadata:          metadata,
	}
}

// ---- 参数清洗（对应 BuiltinToolRuntimeContext 的静态方法）----

// NormalizeWords 清洗黑话查询词条列表。
func NormalizeWords(raw []any) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{})
	for _, item := range raw {
		s, ok := item.(string)
		if !ok {
			continue
		}
		word := strings.TrimSpace(s)
		if word == "" {
			continue
		}
		if _, exists := seen[word]; exists {
			continue
		}
		seen[word] = struct{}{}
		out = append(out, word)
	}
	return out
}

// CoerceInt 把任意值转成 int，失败时返回 default。
func CoerceInt(value any, def int) int {
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case bool:
		if v {
			return 1
		}
		return 0
	case string:
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
			return n
		}
	}
	return def
}
