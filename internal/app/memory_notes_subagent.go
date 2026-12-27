package app

// 本文件实现：
//   1. subagent 真实执行器（派子代理干活）——把 maisaka 的
//      subagent.RunRounds 与 tools 执行器接到 LLM；
//   2. 记忆 + 笔记的统一召回（注入推理循环）；
//   3. 笔记服务适配器（tools.NotesAccess）。
//
// 对应 Python：src/maisaka/subagent_tasks.py 的 SubAgentRunner
// 与 src/maisaka/memory/heuristic_injector.py 的召回注入。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/maisaka"
	"github.com/maibot/maibot/internal/maisaka/subagent"
	"github.com/maibot/maibot/internal/maisaka/tools"
	"github.com/maibot/maibot/internal/memory"
	memprovider "github.com/maibot/maibot/internal/memory/provider"
	"github.com/maibot/maibot/internal/memory/sessionsearch"
	"github.com/maibot/maibot/internal/notes"
	"github.com/maibot/maibot/internal/paths"
	"github.com/maibot/maibot/internal/visibility"
)

// subagentMaxRounds 是子代理单次任务的最大轮数。
const subagentMaxRounds = 8

// SubAgentFinishedHook 是子代理完成后的回调（onFinished 风格）。
//
// taskID 是本次派发的任务标识，conclusion 是子代理结论。
// 由 app 层接到 Runtime.QueueSubagentResult，让结论作为"下一轮"的
// 新消息出现，而不是中途污染当前回合（对应 Hermes async_delegation 语义）。
type SubAgentFinishedHook func(taskID, conclusion string)

// subagentNonInteractiveApprover 是子代理用的**非交互**命令审批器。
//
// ⚠️ **为什么不能等人工** ✓：子代理执行器调的是 `approver.ApproveCommand` ✓，
// 而它**会等人工决议**（`internal/authz/approval.go` 的 `Wait` ✓）⇒
// 三个子代理槽位可以被「**等着审批**」占满 ✗ ⇒ 子代理从此卡住 ✗。
// Hermes 的做法：给子进程装**非交互审批回调 + 默认拒绝**
// （`tools/delegate_tool_config.py:37-43` ✓）。
//
// ⇒ 这里照此办理 ✓：**只有安全命令自动放行** ✓，其余**一律拒绝** ✓
// （失败关闭 ✓），并把原因写进工具结果 ✓（模型能看见「被拒了」✓，从而换个路子 ✓）。
type subagentNonInteractiveApprover struct{}

// ApproveCommand 实现 authz.CommandApprover（非交互 ✓）。
func (subagentNonInteractiveApprover) ApproveCommand(ctx context.Context, session, tool, command, workdir string) authz.Decision {
	risk := authz.ClassifyCommandIn(command, workdir)
	if risk.Level == authz.RiskSafe {
		return authz.Decision{Approved: true, Source: "subagent_auto_safe", Reason: "安全命令（子代理不做交互式审批）"}
	}
	return authz.Decision{
		Approved: false,
		Source:   "subagent_non_interactive",
		Reason:   "子代理不能等待人工审批：需要审批的命令一律拒绝（请让会话操作员执行，或说明你的需求由操作员确认）",
	}
}

// subagentEnv 是子代理执行器可用的能力集合（由 app 层装配）。
type subagentEnv struct {
	sessionID     string
	computerTools map[string]contracts.Tool
	approver      authz.CommandApprover
	skills        tools.SkillsAccess
	sessionSearch tools.SessionSearchAccess
	// policy 是权限判定器；nil = 跳过判定（仅在权限系统未启用时 ✓）。
	//
	// ⚠️ **子代理的工具调用必须过权限判定** ✓ ——
	// 主路径在 `internal/maisaka/tool_execution.go` 的 `runBuiltinTool` 里判 ✓，
	// 而子代理这条路径**绕过了它** ✗ ⇒
	// 普通用户的一句话 → 主代理派单 → 子代理调 **operator 级**工具 ⇒ **越权** ✗✗。
	policy *authz.Policy
	// principal 是子代理执行时的主体身份（**必须与主循环同一个** ✓）。
	principal authz.Principal
	// worktree 是可选的 Git worktree 隔离器；nil 表示退回主工作区。
	// 只有普通派活 subagent 接入；复盘/自复盘不改变工具工作区。
	worktree *subagentWorktreeIsolation
}

// makeSubagentRunner 返回真实的子代理执行器。
//
// 子代理 = 独立的 LLM 会话：拿到任务描述与被授权的工具清单，
// 自主决定调用哪些工具、何时结束，最后给出结论文本。
// 结论只回传给主循环，不直接发消息（对应 Python 的 reply 隔离语义）。
//
// onFinished 可为 nil；非 nil 时在结论产出后回调，供上层把结果
// 推入运行时延迟队列（[子代理完成] 标记）。前台调用的即时返回值
// 不受影响——HandleSubagent 仍然拿到完整 outcome。
func makeSubagentRunner(mgr *llm.Manager, llmTools []llm.ToolOption, env subagentEnv, onFinished SubAgentFinishedHook) tools.SubAgentRunnerFunc {
	return func(ctx context.Context, task string, granted []string) (tools.SubAgentOutcome, error) {
		if mgr == nil {
			return tools.SubAgentOutcome{}, fmt.Errorf("LLM 管理器未注入")
		}
		grantedSet := make(map[string]struct{}, len(granted))
		for _, name := range granted {
			grantedSet[name] = struct{}{}
		}

		// 子代理可用的工具 = 被授权 ∩ 主循环暴露的工具。
		available := make([]llm.ToolOption, 0, len(granted))
		for _, t := range llmTools {
			if _, ok := grantedSet[t.Name]; ok {
				available = append(available, t)
			}
		}
		// 子代理不允许再开子代理，也不允许直接 reply（结论由主循环发送）。
		delete(grantedSet, "subagent")
		delete(grantedSet, "reply")
		delete(grantedSet, "stop")

		// 可选 worktree 隔离：nil 表示未启用；显式降级返回 nil session。
		//
		// ⚠️ **必须在构造 executor 之前完成**：subagentToolExecutor 按值捕获 env；
		// 如果先建 executor 再替换 env.computerTools，子代理仍会用旧工具表 ——
		// 那是“模型看到了成功执行、实际写的是共享工作区或根本没执行”的假隔离。
		session, worktreeErr := env.worktree.prepare(ctx, task)
		if worktreeErr != nil {
			return tools.SubAgentOutcome{}, worktreeErr
		}
		if session != nil {
			env.computerTools = session.tools
		}

		// 工具执行器：把工具名路由到对应处理器。
		executor := subagentToolExecutor(available, env)

		caller := func(callCtx context.Context, history []string, toolsAvailable bool) (subagent.RoundResult, error) {
			messages := make([]llm.ContentMessage, 0, len(history)+1)
			messages = append(messages, llm.SystemText(
				"你是 wzai 的子代理。完成主代理交给你的任务：可以多轮调用工具收集信息，"+
					"最后给出简明结论。不要直接向用户发消息。"))
			for _, h := range history {
				messages = append(messages, llm.UserText(h))
			}
			req := &llm.ChatRequest{Messages: messages}
			if toolsAvailable && len(available) > 0 {
				req.Tools = available
				req.ToolChoice = "auto"
			}
			resp, _, err := mgr.CompleteWithQuality(callCtx, "utils", req)
			if err != nil {
				return subagent.RoundResult{}, err
			}
			round := subagent.RoundResult{Content: resp.Content}
			for _, tc := range resp.ToolCalls {
				args := map[string]any{}
				_ = json.Unmarshal(tc.Arguments, &args)
				round.ToolCalls = append(round.ToolCalls, subagent.ToolCall{
					CallID: tc.ID, FuncName: tc.Name, Args: args,
				})
			}
			return round, nil
		}

		conclusion, usage := subagent.RunRounds(ctx, task, subagentMaxRounds, caller, executor)
		// 结束检查独立于 subagent 是否成功：有工作保留，无工作清理。
		if session != nil {
			note, finishErr := session.finish()
			if finishErr != nil {
				return tools.SubAgentOutcome{}, finishErr
			}
			conclusion = appendWorktreeNote(conclusion, note)
		}
		// onFinished 风格回调：把结论推入运行时延迟队列，
		// 作为下一轮的新消息出现（绝不中途污染当前回合）。
		//
		// ⚠️ **只有后台形态才回灌**：同步形态下结论已经作为工具结果
		// 直接回给模型了，再回灌一次会让同一条结论在下一轮**重复出现一次**
		// （真 bug）。后台形态由 ctx 上的标记识别。
		//
		// ⚠️ 本路径（app 层的 hook）与 runtime 的 SubAgentResultSink
		// **互斥**：后台完成回灌只走 runtime 那一条（它能识别被 stop 的
		// 任务并抑制回灌），所以这里的 hook 在后台形态下**必须传 nil**，
		// 否则同一条结论会被回灌两次。
		if onFinished != nil && strings.TrimSpace(conclusion) != "" && tools.IsBackgroundSubagent(ctx) {
			onFinished(tools.BackgroundSubagentTaskID(ctx), conclusion)
		}
		return tools.SubAgentOutcome{Conclusion: conclusion, ToolUsage: usage}, nil
	}
}

// subagentToolExecutor 构造子代理的工具执行闭包。
//
// 工具实现集中在 tools.HandlerMap；这里把它包成 subagent.ToolExecutor。
func subagentToolExecutor(available []llm.ToolOption, env subagentEnv) subagent.ToolExecutor {
	specByName := make(map[string]llm.ToolOption, len(available))
	for _, t := range available {
		specByName[t.Name] = t
	}
	return func(ctx context.Context, call subagent.ToolCall) (string, bool, error) {
		if _, ok := specByName[call.FuncName]; !ok {
			return "", false, fmt.Errorf("工具 %s 未授权或不存在", call.FuncName)
		}
		// ⚠️ **权限判定** ✓：子代理的工具调用**必须**过 authz ✓ ——
		// 否则「被授权的工具」=「清单里出现过」✗ ⇒
		// 普通用户 → 主代理派单 → 子代理调 operator 级工具 ⇒ **越权** ✗✗。
		// （与主路径 `runBuiltinTool` 的判定**同一套** `policy.Check` ✓。）
		if env.policy != nil {
			if err := env.policy.Check(env.principal, call.FuncName); err != nil {
				return fmt.Sprintf("工具 %s 被拒绝：%v。（如需使用该能力，请让会话操作员执行，或说明你的需求由操作员确认。）",
					call.FuncName, err), false, nil
			}
		}
		// 电脑沙盒工具（子代理独占的执行端）。
		if tool, ok := env.computerTools[call.FuncName]; ok {
			if env.approver != nil && call.FuncName == "run_command" {
				command, _ := call.Args["command"].(string)
				decision := env.approver.ApproveCommand(ctx, env.sessionID, call.FuncName, command, "")
				if !decision.Approved {
					return fmt.Sprintf("命令未获批准（%s）：%s", decision.Source, decision.Reason), false, nil
				}
			}
			value, err := tool.Execute(ctx, call.Args)
			if err != nil {
				return fmt.Sprintf("工具 %s 执行失败：%v", call.FuncName, err), false, nil
			}
			data, err := json.MarshalIndent(value, "", "  ")
			if err != nil {
				return fmt.Sprintf("%v", value), true, nil
			}
			return string(data), true, nil
		}
		handler := subagentHandlerFor(call.FuncName)
		if handler == nil {
			return "", false, fmt.Errorf("工具 %s 没有可用的执行器", call.FuncName)
		}
		result := handler(&tools.RuntimeContext{Skills: env.skills, SessionSearch: env.sessionSearch}, tools.Invocation{
			ToolName:  call.FuncName,
			CallID:    call.CallID,
			Arguments: call.Args,
		})
		if !result.Success {
			return result.Content, false, nil
		}
		return result.Content, true, nil
	}
}

// subagentHandlerFor 按工具名返回处理器。
func subagentHandlerFor(name string) func(*tools.RuntimeContext, tools.Invocation) tools.Result {
	handlers := map[string]func(*tools.RuntimeContext, tools.Invocation) tools.Result{
		"query_memory":         tools.HandleQueryMemory,
		"note_search":          tools.HandleNoteSearch,
		"note_add":             tools.HandleNoteAdd,
		"skill_list":           tools.HandleSkillList,
		"skill_view":           tools.HandleSkillView,
		"skill_create":         tools.HandleSkillCreate,
		"skill_update":         tools.HandleSkillUpdate,
		"skill_delete":         tools.HandleSkillDelete,
		"wait":                 tools.HandleWait,
		"read_tool_result":     tools.HandleReadToolResult,
		"tool_search":          tools.HandleToolSearch,
		"view_forward_message": tools.HandleViewForwardMessage,
	}
	return handlers[name]
}

// memoryRecallFunc 组装长期记忆（A_Memorix）+ 笔记的统一召回。
//
// 返回的每一项都会以"- 内容"形式注入推理循环的系统提示。
//
// 守嘴（两轴模型）：召回按“当前发言场合”标注可引用性。
// 场合从 context 取（visibility.WithAudience 注入）：
//   - 私聊内容在群里**仍然会被召回**（agent 心里要知道，不失忆），
//     但标记为不可引用（Quotable=false）；
//   - 注入块会明确告诉模型“知道但不要说”，避免它照实复述或矢口否认。
func memoryRecallFunc(kernel *memory.Kernel, noteSvc *notes.Service) maisaka.MemoryRecallFunc {
	return func(ctx context.Context, query string, limit int) ([]maisaka.MemoryRecallItem, error) {
		out := make([]maisaka.MemoryRecallItem, 0, limit)
		audience, hasAudience := visibility.AudienceFrom(ctx)

		// 1. 长期对话记忆。
		if kernel != nil {
			opts := map[string]any{}
			if hasAudience {
				opts["_visibility_audience"] = audience
			}
			hits, err := kernel.Search(ctx, query, limit/2+1, opts)
			if err != nil {
				return nil, err
			}
			for _, hit := range hits {
				line := strings.TrimSpace(hit.Content)
				if line == "" {
					continue
				}
				out = append(out, maisaka.MemoryRecallItem{
					Content:  line,
					Quotable: hit.Quotable,
					Own:      isOwnOf(hit, audience.UserID),
				})
			}
		}

		// 2. 笔记（重要性优先）。
		if noteSvc != nil {
			var noteHits []contracts.MemoryHit
			if hasAudience {
				noteHits = noteSvc.SearchAsMemory(ctx, query, limit/2+1, audience)
			} else {
				noteHits = noteSvc.SearchAsMemory(ctx, query, limit/2+1)
			}
			for _, hit := range noteHits {
				out = append(out, maisaka.MemoryRecallItem{
					Content:  hit.Content,
					Quotable: hit.Quotable,
					Own:      isOwnOf(hit, audience.UserID),
				})
			}
		}

		if len(out) > limit {
			out = out[:limit]
		}
		return out, nil
	}
}

// isOwnOf 判断这条内容是否属于当前说话人。
//
// “归属人 == 当前说话人”意味着：这是你自己的私事，群里被本人问起时
// 可以确认“我们私下聊过”（本人就在场，不算泄密）。
func isOwnOf(hit contracts.MemoryHit, currentUserID string) bool {
	if currentUserID == "" {
		return false
	}
	owner := ownerUserIDOf(hit)
	return owner != "" && owner == currentUserID
}

// ownerUserIDOf 从命中元数据里取归属人（“这是谁的私事”）。
func ownerUserIDOf(hit contracts.MemoryHit) string {
	if hit.Metadata == nil {
		return ""
	}
	owner, _ := hit.Metadata["owner_user_id"].(string)
	return owner
}

// ---- 笔记适配器 ----

// notesAdapter 把 notes.Service 适配为 tools.NotesAccess。
type notesAdapter struct {
	svc *notes.Service
	// sessionID 是当前会话（笔记按会话绑定，守嘴用）。
	sessionID string
	// isGroup 标记当前是否群聊（决定写入时的默认可见域）。
	isGroup bool
	// userID 是当前说话人（私聊时是对方用户）。
	//
	// 用途：记录“这笔私密内容是谁的”，群里被本人问起时可以确认
	// “我们私下聊过”（本人就在场，不算泄密）。
	userID string
	// guard 是守嘴检查器（私聊写入时登记敏感片段）。
	guard *maisaka.DiscretionGuard
}

// Add 写入笔记。
//
// 守嘴：可见域按当前场合推导——私聊写 private（只在私聊可见），
// 群聊写 session（不跨群串味）。绝不默认 public。
//
// 私聊写入时把内容登记为敏感片段：万一它以后因为旧数据或别的路径
// 出现在群聊上下文里，发言前守卫还能兜住。
func (n notesAdapter) Add(ctx context.Context, kind, content, tags string, importance int) (uint, error) {
	scope := visibility.DefaultScopeForChat(n.isGroup)
	if scope == visibility.ScopePrivate && n.guard != nil {
		n.guard.RegisterSecret(content)
	}
	return n.svc.AddOwned(ctx, notes.ParseKind(kind), content, n.sessionID, n.userID, scope, tags, importance)
}

// Update 更新笔记。
func (n notesAdapter) Update(ctx context.Context, id uint, content, tags string, importance int) (bool, error) {
	return n.svc.Update(ctx, id, content, tags, importance)
}

// Delete 归档笔记。
func (n notesAdapter) Delete(ctx context.Context, id uint) (bool, error) {
	return n.svc.Delete(ctx, id)
}

// List 列出笔记（按当前场合过滤可见域）。
func (n notesAdapter) List(ctx context.Context, kind, sessionID, tags string, limit int) ([]tools.NoteEntry, error) {
	items, err := n.svc.List(ctx, notes.ListOptions{
		Kind:              notes.ParseKind(kind),
		SessionID:         sessionID,
		Tags:              tags,
		Limit:             limit,
		Audience:          n.audience(),
		EnforceVisibility: true,
	})
	if err != nil {
		return nil, err
	}
	return noteEntries(items), nil
}

// Search 检索笔记（按当前场合过滤可见域）。
func (n notesAdapter) Search(ctx context.Context, query string, limit int) ([]tools.NoteEntry, error) {
	items, err := n.svc.Search(ctx, query, limit, n.audience())
	if err != nil {
		return nil, err
	}
	return noteEntries(items), nil
}

// audience 返回当前适配器对应的发言场合。
func (n notesAdapter) audience() visibility.Audience {
	return visibility.Audience{
		IsGroup:   n.isGroup,
		SessionID: n.sessionID,
	}
}

func noteEntries(items []db.Note) []tools.NoteEntry {
	out := make([]tools.NoteEntry, 0, len(items))
	for _, n := range items {
		out = append(out, tools.NoteEntry{
			ID: n.ID, Kind: n.Kind, Content: n.Content,
			Tags: n.Tags, Importance: n.Importance,
			UpdatedAt: n.UpdatedAt.Format("2006-01-02 15:04"),
		})
	}
	return out
}

var _ tools.NotesAccess = notesAdapter{}

// providerNotesAdapter 把 notes.Service 适配为 memory/provider.NoteStore
// （供内置记忆提供方合并笔记召回）。与上面的 notesAdapter 签名不同：
// Add 需要 sessionID。
type providerNotesAdapter struct {
	svc *notes.Service
}

// SearchAsMemory 按关键词检索笔记并转成统一的 MemoryHit（按场合过滤）。
func (n providerNotesAdapter) SearchAsMemory(ctx context.Context, query string, limit int, aud ...visibility.Audience) []contracts.MemoryHit {
	return n.svc.SearchAsMemory(ctx, query, limit, aud...)
}

// Add 写入一条笔记（保留 sessionID 归属）。
func (n providerNotesAdapter) Add(ctx context.Context, kind, content, sessionID, tags string, importance int) (uint, error) {
	return n.svc.Add(ctx, notes.ParseKind(kind), content, sessionID, tags, importance)
}

var _ memprovider.NoteStore = providerNotesAdapter{}

// ---- 记忆工具适配（query_memory 用）----

// memoryToolAdapter 把 memory.Kernel 适配为 tools.MemorySearch。
type memoryToolAdapter struct {
	kernel *memory.Kernel
	// audience 是当前发言场合（守嘴：群聊检索不到私聊记忆）。
	audience visibility.Audience
}

// Search 实现 tools.MemorySearch。
func (m memoryToolAdapter) Search(ctx context.Context, query string, limit int, mode string, opts map[string]any) (tools.MemorySearchResult, error) {
	if m.kernel == nil {
		return tools.MemorySearchResult{Success: false, Error: "记忆内核未启用"}, nil
	}
	if limit <= 0 {
		limit = 5
	}
	// 守嘴：把当前场合带进检索选项（群聊过滤掉私聊记忆）。
	if opts == nil {
		opts = map[string]any{}
	}
	opts["_visibility_audience"] = m.audience
	hits, err := m.kernel.Search(ctx, query, limit, opts)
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

var _ tools.MemorySearch = memoryToolAdapter{}

// ---- 接线辅助 ----

// applyRuntimeDependencies 把记忆/笔记/子代理注入一个会话运行时。
//
// 由 wiring 的 factory 在创建每个 Runtime 后调用。
func (w *wiring) applyRuntimeDependencies(rt *maisaka.Runtime) {
	// 记忆召回（长期记忆 + 笔记统一检索）——旧路径保留为回退。
	rt.SetMemoryRecall(memoryRecallFunc(w.memoryKernel(), w.noteSvc))

	// 记忆提供方（Hermes MemoryProvider 移植）：每个会话一个独立实例，
	// 绑定到 registry（一个实例只服务一个 agent）。注入后推理循环优先
	// 走 provider 的后台召回 + 缓存快路径；未命中再回退到上面的旧路径。
	//
	// 守嘴：把当前会话的场合（群聊/私聊）传给 provider，它决定写入记忆
	// 时的可见域，并在召回时按场合过滤。
	audience := visibility.Audience{
		IsGroup:   rt.IsGroupChat(),
		SessionID: rt.SessionID(),
		UserID:    rt.UserID(),
	}
	if prov := w.memoryProviderFor(rt.SessionID(), audience); prov != nil {
		rt.SetMemoryProvider(prov)
	}

	// 笔记工具（守嘴：可见域按当前场合推导，私聊内容不外泄）。
	if w.noteSvc != nil {
		rt.SetNotes(notesAdapter{
			svc:       w.noteSvc,
			sessionID: rt.SessionID(),
			isGroup:   rt.IsGroupChat(),
			userID:    rt.CurrentAudience().UserID,
			guard:     rt.DiscretionGuard(),
		})
	}

	// 技能系统（skill_* 工具 + 提示词技能索引）。
	if w.skillSvc != nil {
		rt.SetSkills(tools.SkillServiceAdapter{Svc: w.skillSvc})
	}

	// 跨会话历史检索（session_search 工具）：直接查 mai_messages 表。
	// 数据库不可用时静默跳过，工具会自行返回“未启用”。
	if gdb, err := db.Get(); err == nil && gdb != nil {
		rt.SetSessionSearch(sessionsearch.New(gdb))
	}

	// 技能自改进闭环：记录工具序列，提示模型把重复流程沉淀成技能。
	if w.skillCurator != nil {
		rt.SetSkillCurator(w.skillCurator)
	}

	// 守嘴：发言前检查器（群里回复若引用私密内容会被拦截）。
	if w.discretionGuard != nil {
		rt.SetDiscretionGuard(w.discretionGuard)
	}

	// 自我复盘：每轮结束后独立回顾并把经验沉淀进技能库/笔记
	// （Hermes background_review 对齐）。复盘者只有写入类工具。
	rt.SetSelfReviewRunner(newSelfReviewRunner(w.llm, w.subagentTools(), subagentEnv{
		sessionID:     rt.SessionID(),
		computerTools: w.computerToolMapRaw(),
		approver:      subagentNonInteractiveApprover{},
		skills:        tools.SkillServiceAdapter{Svc: w.skillSvc},
		sessionSearch: sessionSearchAccessor(w.gdb),
		policy:        w.policy,
		principal:     rt.CurrentPrincipal(),
	}))

	// 自动技能整合：自我复盘之后触发（复盘最容易长出重叠技能）。
	// 与手动命令 `.human skills consolidate` 走同一个 Service 入口。
	rt.SetSkillConsolidator(skillConsolidatorAdapter{svc: w.skillSvc})

	// 复盘：派独立审查子代理复核最近的工作（Hermes /review 对齐）。
	//
	// 审查者在独立上下文里跑，结论通过延迟队列回到会话；
	// 审查者拥有完整工具集（含电脑沙盒），能真的去查证。
	rt.SetReviewRunner(newReviewRunner(w.llm, w.subagentTools(), subagentEnv{
		sessionID:     rt.SessionID(),
		computerTools: w.computerToolMapRaw(),
		approver:      subagentNonInteractiveApprover{},
		skills:        tools.SkillServiceAdapter{Svc: w.skillSvc},
		sessionSearch: sessionSearchAccessor(w.gdb),
		policy:        w.policy,
		principal:     rt.CurrentPrincipal(),
	}, func(taskID, conclusion string) {
		rt.QueueSubagentResult(taskID, conclusion)
		w.log.Debugf("复盘结论已入延迟队列: session=%s task=%s", rt.SessionID(), taskID)
	}))

	// 子代理执行器（派子代理干活）。
	//
	// ⚠️ **onFinished 传 nil**：结论的回灌**不由这里**负责。
	//
	// Python 的口径（reference/MaiBot/src/maisaka/builtin_tool/subagent.py:416-445
	// 与 runtime.py:762-784）：
	//   - **后台形态**：由 task_manager.start(on_finished=runtime.deliver_subagent_result)
	//     统一回灌 —— Go 侧对应 runtime 的 SubAgentResultSink（见
	//     internal/maisaka/runtime.go 的 BuildToolRuntimeContext）。
	//     放在那里才能知道任务**最终状态**（被 stop 的任务不回灌）。
	//   - **同步形态**：结论直接作为工具结果回给模型（走普通工具结果的
	//     延迟队列），**不再另外回灌**。
	//
	// 旧实现在这里无条件回灌 ⇒ 同步形态下同一条结论会在下一轮
	// **重复出现两次**（一次是普通工具结果，一次是 [子代理完成]）——真 bug。
	sessionID := rt.SessionID()
	rt.SetSubAgentRunner(makeSubagentRunner(w.llm, w.subagentTools(), subagentEnv{
		sessionID:     sessionID,
		computerTools: w.computerToolMapRaw(),
		approver:      subagentNonInteractiveApprover{},
		skills:        tools.SkillServiceAdapter{Svc: w.skillSvc},
		sessionSearch: sessionSearchAccessor(w.gdb),
		policy:        w.policy,
		principal:     rt.CurrentPrincipal(),
		// 只有普通派活接入可选 worktree 隔离；复盘/自复盘不改工作区。
		worktree: w.subagentWorktreeIsolation(),
	}, nil))

	// 后台委派开关（feature flag）：对应 Python 的
	// capabilities.advanced_sub_agent。默认关闭 ⇒ subagent 保持同步行为；
	// 打开后 subagent 立即返回任务 id，结论在任务结束时回灌。
	rt.SetBackgroundSubagent(w.capabilitiesAdvancedSubAgent())

	// 子代理停滞检测阈值（Hermes 口径默认 450s/1200s ✓）。
	//
	// ⚠️ **这是 SetSubAgentStallConfig 的唯一生产调用方** ✓ ——
	// 没有它，这个方法就只是躺在树里当摆设（阈值永远是默认值，改不动）。
	rt.SetSubAgentStallConfig(w.subAgentStallConfig())
}

// subAgentStallConfig 把配置里的**停滞检测阈值**转成 subagent.StallConfig。
//
// ⚠️ **0（未配置）⇒ 传 0** ⇒ subagent 侧用 Hermes 默认
// （闲置 450s / 在途调用 1200s）✓ —— 阈值常量**只有一份**
// （在 internal/maisaka/subagent）✓，这里**不复制数值** ✓。
//
// 配置不可用时返回零值（= Hermes 默认 ⇒ 最保守 ✓）。
func (w *wiring) subAgentStallConfig() subagent.StallConfig {
	if w.cfg == nil {
		return subagent.StallConfig{}
	}
	cfg := w.cfg.Config()
	if cfg == nil {
		return subagent.StallConfig{}
	}
	secs := cfg.Capabilities.SubAgentStallTimeoutSeconds
	if secs <= 0 {
		return subagent.StallConfig{}
	}
	timeout := time.Duration(secs) * time.Second
	// 两档（闲置 / 在途调用）**同时**用这个阈值 ⇒ 便于本地调小做演练 ✓。
	return subagent.StallConfig{IdleTimeout: timeout, ToolTimeout: timeout}
}

// capabilitiesAdvancedSubagent 读取配置里的后台委派开关。
//
// 配置不可用时返回 false（保持同步行为 = 最保守）。
func (w *wiring) capabilitiesAdvancedSubAgent() bool {
	if w.cfg == nil {
		return false
	}
	cfg := w.cfg.Config()
	if cfg == nil {
		return false
	}
	return cfg.Capabilities.AdvancedSubAgent
}

// sessionSearchAccessor 用给定数据库构造跨会话检索适配器；gdb 为 nil 时返回 nil。
func sessionSearchAccessor(gdb *gorm.DB) tools.SessionSearchAccess {
	if gdb == nil {
		return nil
	}
	return maisaka.NewSessionSearchAccess(sessionsearch.New(gdb))
}

// memoryProviderFor 为某个会话取得（必要时创建并绑定）记忆提供方。
//
// 一个 provider 实例只绑定一个 agent/session：registry 保证重复绑定报错、
// 同一 agent 幂等复用。未启用记忆内核时返回 nil（能力降级）。
//
// aud 描述该会话的场合（群聊/私聊），决定 provider 写入记忆时的可见域
// 以及召回时的过滤范围——这是守嘴机制在记忆链路上的关键一环。
func (w *wiring) memoryProviderFor(sessionID string, aud visibility.Audience) memprovider.Provider {
	if w.memoryProviders == nil || w.memoryKernel() == nil {
		return nil
	}
	binding, err := w.memoryProviders.Bind(sessionID, "")
	if err != nil {
		w.log.Warnf("绑定记忆提供方失败 (session=%s): %v", sessionID, err)
		return nil
	}
	if binding.Created {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := binding.Provider.Initialize(ctx, memprovider.InitOptions{
			SessionID:    sessionID,
			InstanceHome: paths.InstanceRoot(),
			Platform:     "",
			AgentContext: "primary",
			IsGroupChat:  aud.IsGroup,
			UserID:       aud.UserID,
		}); err != nil {
			w.log.Warnf("初始化记忆提供方失败 (session=%s): %v", sessionID, err)
			w.memoryProviders.Unbind(sessionID)
			return nil
		}
	}
	return binding.Provider
}

// buildDefaultMemoryProvider 构造内置记忆提供方并注册到 registry。
//
// 包装既有 memory.Service.Kernel() + notes.Service：Prefetch 用
// kernel.Search + notes.Search 合并；SyncTurn 异步写入 kernel。
func (w *wiring) buildDefaultMemoryProvider() {
	if w.memoryProviders == nil {
		w.memoryProviders = memprovider.NewRegistry()
	}
	if w.memoryProvider != nil {
		return
	}
	store := w.memoryKernel()
	if store == nil && w.noteSvc == nil {
		return
	}
	var noteStore memprovider.NoteStore
	if w.noteSvc != nil {
		noteStore = providerNotesAdapter{svc: w.noteSvc}
	}
	prov := memprovider.NewBuiltin(store, noteStore, memprovider.BuiltinConfig{})
	w.memoryProvider = prov
	w.memoryProviders.Register("builtin", func(string) (memprovider.Provider, error) {
		// registry 的工厂路径按需新建实例（不共享 w.memoryProvider）。
		return memprovider.NewBuiltin(store, noteStore, memprovider.BuiltinConfig{}), nil
	})
	if err := w.memoryProviders.SetActive("builtin"); err != nil {
		w.log.Warnf("激活内置记忆提供方失败: %v", err)
	}
}

// memoryKernel 取记忆内核（可能为 nil）。
func (w *wiring) memoryKernel() *memory.Kernel {
	if w.memorySvc == nil {
		return nil
	}
	return w.memorySvc.Kernel()
}

// subagentTools 返回子代理可被授权的工具定义。
func (w *wiring) subagentTools() []llm.ToolOption {
	availability := &tools.AvailabilityContext{}
	cfg := tools.CatalogConfig{
		MemoryQueryEnabled: w.memorySvc != nil,
		PlannerSubagent:    false, // 子代理不允许再开子代理
		// 子代理也能查跨会话历史（调研类任务常用）。
		SessionSearchEnabled: w.gdb != nil,
	}
	entries := tools.FilterEntries(tools.AllEntries(cfg), cfg, nil, nil, availability)
	specs := make([]llm.ToolOption, 0, len(entries))
	for _, entry := range entries {
		spec := entry.Spec()
		tool := llm.ToolOption{Name: spec.Name, Description: spec.Description}
		if spec.Parameters != nil {
			tool.Parameters = spec.Parameters
		}
		specs = append(specs, tool)
	}
	// 子代理独占电脑沙盒工具——聊天 agent 不持有（职责分离：
	// 聊天循环永不被长任务阻塞，命令执行全部发生在子代理会话里）。
	for name, toolOpt := range w.computerToolSpecs() {
		specs = append(specs, toolOpt)
		_ = name
	}
	return specs
}

// computerToolSpecs 把电脑沙盒工具转为 LLM 工具定义。
func (w *wiring) computerToolSpecs() map[string]llm.ToolOption {
	if w.computerSvc == nil {
		return nil
	}
	reg := &simpleToolRegistry{}
	if err := w.computerSvc.RegisterTools(reg); err != nil {
		w.log.Warnf("注册电脑工具失败: %v", err)
		return nil
	}
	out := make(map[string]llm.ToolOption, len(reg.tools))
	for name, tool := range reg.tools {
		out[name] = llm.ToolOption{
			Name:        tool.Name(),
			Description: tool.Description(),
			Parameters:  tool.Parameters(),
		}
	}
	return out
}

// ensureContractsUsed 保持 contracts 导入（MemoryRecord 在别处使用）。
var _ = contracts.MemoryRecord{}
