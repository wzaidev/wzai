package wzai

// 本文件移植 src/maisaka/reasoning_engine.py 的核心推理循环（精简版）。
//
// 推理循环：build context → call planner model via llm.Manager →
// parse tool calls → execute tools → feed results back → produce reply or wait/stop。
// 真实的上下文构建、工具执行、发送由 runtime 与 tools 包协作完成。

import (
	"context"
	"fmt"
	"strings"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/visibility"
	wzaiCtx "github.com/maibot/maibot/internal/wzai/context"
)

// ReasoningEngine 是 wzai 推理引擎，对应 MaisakaReasoningEngine。
type ReasoningEngine struct {
	runtime *Runtime
}

// NewReasoningEngine 创建推理引擎。
func NewReasoningEngine(rt *Runtime) *ReasoningEngine {
	return &ReasoningEngine{runtime: rt}
}

// RunCycle 运行一次完整的推理循环。
//
// 对应 Python 的 run_loop（单轮）：把待处理消息转为上下文 → 调用 planner →
// 解析工具调用 → 执行 → 反馈 → 直到 reply/wait/stop 或达到轮数上限。
//
// 与 Hermes 对齐的四个守卫（都在本回合内生效，不污染跨回合状态）：
//   - IterationBudget：轮次预算 + 临近上限提醒 + 一次无工具宽限调用；
//   - EmptyGuard：空回复重试，识别“确定性空回复”后不再白烧钱；
//   - ToolLoopGuard：同一工具 + 同一参数连续重复时拒绝执行并提示换做法；
//   - IsRunawayRepetition：发送前拦截退化重复的回复。
func (e *ReasoningEngine) RunCycle(ctx context.Context, pending []*message.SessionMessage) error {
	if len(pending) == 0 {
		return nil
	}
	// 把会话级模型覆盖与群级沙盒目标绑定到本轮所有请求/工具执行上下文，
	// 后续同步/异步路径都从该 ctx 捕获值，不跨会话泄漏。
	ctx = e.runtime.requestContext(ctx)

	// 回合收尾必须清掉本会话的中断位：打断是「回合级」的（对应 Hermes
	// turn_finalizer.py 收尾时的 agent.clear_interrupt()）。
	//
	// 漏掉这一步的后果不是「打断失效」，而是相反：一旦用户发过一次 `.stop`，
	// 中断位就永远保持置位 ⇒ 之后每条新消息都在安全点②直接 return nil
	// （不调模型、不回复、也不报错），整个会话看起来像「突然不理人了」。
	// 用 defer 保证所有返回路径（正常结束、提前 return、错误、panic）都会清位。
	// 清位只在回合真正结束后发生，安全点①②③里绝不能清
	// （清早了 ⇒ 后续工具又继续跑，打断就只挡了最后一句）。
	defer func() {
		if e.runtime != nil {
			e.runtime.ClearInterrupt()
		}
	}()

	// 本回合的**来源消息 ID** —— 回复去重的唯一可信依据。
	//
	// ⚠️ 必须在回合开头就取好并一路传下去：去重键只能来自 Runtime 已知的
	// 事实（这批待处理消息里最新的那条），**不能**用模型自己填的 msg_id。
	// 详见 replyIntent 的注释。
	sourceMessageID := turnSourceMessageID(pending)

	// 1. 把待处理消息并入历史。
	var userParts []string
	for _, msg := range pending {
		if err := e.ingestMessageToHistory(ctx, msg); err != nil {
			e.runtime.log.Warnf("%s 入站消息转换失败: %v", e.runtime.LogPrefix(), err)
		}
		if msg.ProcessedPlainText != nil {
			if text := strings.TrimSpace(*msg.ProcessedPlainText); text != "" {
				userParts = append(userParts, text)
			}
		}
	}
	e.runtime.mu.Lock()
	e.runtime.lastUserText = strings.Join(userParts, " ")
	e.runtime.lastAssistantReply = ""
	e.runtime.mu.Unlock()
	// 回合结束时把这一轮写进长期记忆（异步，不阻塞）。
	defer e.syncTurnToMemory(ctx)
	// 回合结束后触发自我复盘（异步，独立上下文；Hermes background_review 对齐）。
	defer e.selfReviewAfterTurn(ctx)

	// 1.5 上一轮的工具/子代理结果在此刻才注入——绝不中途追加
	// （保护 prompt 缓存，避免工具输出污染正在进行的这一轮）。
	//
	// ⚠️ **分两块注入** ✓：
	//   - 工具结果块 ⇒ system 消息 ✓（宿主自己的工具输出 ✓）；
	//   - 子代理结论块 ⇒ **user 消息** ✓（不可信外部内容 ⇒ 不给系统权威 ✓；
	//     对齐 Hermes：异步委派结果以 user 角色注入新回合 ✓）。
	e.runtime.InjectPendingResults()

	// ⚠️ **回合级打断的安全点 ②**：进入 planner 循环前查一次 ✓ ——
	// 已被打断 ⇒ **不再发起模型调用** ✓（用户已经叫停 ⇒ 不该再烧 token ✓）
	// ⇒ 也不该再发任何消息 ✓（下面 ③ 的发送前闸门也会拦 ✓ ⇒ **双保险** ✓）。
	//
	// ⚠️ **放在 InjectPendingResults 之后** ✓ ——
	// 已经产生的子代理/工具结果**照常入历史** ✓（它们已经花过钱了 ✓ ⇒ 不该丢 ✓），
	// 但**不再据此继续对话** ✓。
	if reason, interrupted := e.runtime.interruptReason(); interrupted {
		e.runtime.log.Infof("%s 回合已被中断，不再发起模型调用：%s", e.runtime.LogPrefix(), reason)
		return nil
	}

	// 2. 每回合独立的守卫状态。
	budget := NewIterationBudget(MaxInternalRounds)
	budget.SetWarningRatio(defaultBudgetWarningRatio)
	emptyGuard := NewEmptyGuard(true, DefaultEmptyCostThresholdUSD)
	toolGuard := NewToolLoopGuard(0)
	emptyRetries := 0
	// usedTools 记录本回合实际执行过的工具（技能自改进闭环的输入）。
	// 用 defer 保证提前 return（reply/stop/错误）时也能记录。
	var usedTools []string
	defer func() { e.runtime.observeToolSequence(usedTools) }()

	// 3. 本回合的提示词注入块只构建一次：同一回合内每轮请求的前缀
	// （记忆/工具/技能说明）保持逐字节一致，命中提供方的前缀缓存。
	// 对应 Hermes 的 "system prompt is byte-stable for the life of a conversation"。
	plannerPrompt := e.buildPlannerPrompt(ctx)

	// 4. 跑 planner 循环。
	for {
		// 回合运行中收到的补充输入在下一个安全点（每轮模型调用前）注入，
		// 相当于在工具调用回合之间插入普通 user 消息（AmritaCore InteractionInbox）。
		e.runtime.drainInteractionHistory()
		if !budget.Consume() {
			// 预算耗尽：给一次不带工具的宽限调用，让模型至少把结论说出来。
			e.runtime.log.Warnf("%s 达到最大内部轮数 %d，执行宽限收尾调用", e.runtime.LogPrefix(), MaxInternalRounds)
			return e.finalAnswerWithoutTools(ctx, plannerPrompt, sourceMessageID,
				BudgetGraceNotice, "budget_exhausted", "宽限收尾调用失败")
		}
		if budget.ShouldWarn() {
			e.runtime.appendSystemHistory(BudgetWarningNotice)
		}

		resp, err := e.callPlanner(ctx, plannerPrompt, true)
		if err != nil {
			return fmt.Errorf("planner 调用失败: %w", err)
		}
		if e.guardLeakResponse(resp) {
			e.handleLeakBlocked(sourceMessageID, "planner")
			return nil
		}
		// 解析工具调用。
		toolCalls := parseToolCalls(resp)
		if len(toolCalls) == 0 {
			text := strings.TrimSpace(resp.Content)
			if text == "" {
				// 空回复守卫：先记录，再决定是否重试。
				emptyGuard.Record(resp.Model, resp.Provider, resp.FinishReason, usageOrNil(resp),
					strings.TrimSpace(resp.Reasoning) != "")
				if emptyGuard.DeterministicEmpty() {
					e.runtime.log.Warnf("%s 连续空回复且签名一致，判定为确定性空回复，停止重试", e.runtime.LogPrefix())
					return nil
				}
				if emptyRetries < emptyGuard.RetryBudget(0) {
					emptyRetries++
					e.runtime.log.Warnf("%s 模型返回空回复，第 %d 次重试", e.runtime.LogPrefix(), emptyRetries)
					e.runtime.appendSystemHistory(EmptyResponseNudge)
					continue
				}
				e.runtime.log.Warnf("%s 空回复重试已用尽，本回合结束", e.runtime.LogPrefix())
				return nil
			}
			// 退化重复守卫：不要把循环出来的垃圾发给用户。
			if IsRunawayRepetition(text) {
				e.runtime.log.Warnf("%s 回复被判定为重复循环，已拦截（长度 %d）", e.runtime.LogPrefix(), len(text))
				return nil
			}
			// 没有工具调用：把纯文本输出当作回复发出（拟人兜底，
			// 对应 Python 版 response_generator 的直发路径）。
			//
			// ⚠️ 这条路径**没有**模型的 msg_id ⇒ 去重键只能来自 Runtime
			// 已知的来源消息 ID；否则同一句话会被重发（适配器重发 /
			// 重连重放 / 回合重入）。
			e.sendReply(text, replyIntent{SourceMessageID: sourceMessageID})
			e.runtime.scheduler.RecordCycleResult("planner_no_tool_end", IsIdleCycleReason("planner_no_tool_end"), e.runtime.IsGroupChat(), false)
			return nil
		}

		// 执行工具调用并决定是否停止循环。
		stop, giveUp, used, err := e.executeToolCalls(ctx, toolCalls, toolGuard, sourceMessageID)
		usedTools = append(usedTools, used...)
		if err != nil {
			return err
		}
		if giveUp {
			// 工具循环守卫判定卡死：不再直接静默结束，而是给模型一次
			// 不带工具的收尾机会（AmritaCore give-up prompt 思路）。
			return e.finalAnswerWithoutTools(ctx, plannerPrompt, sourceMessageID,
				ToolLoopGiveUpNotice, "tool_loop_abort", "工具循环收尾调用失败")
		}
		if stop {
			return nil
		}
	}
}

// finalAnswerWithoutTools 注入收尾提示并做一次不带工具模型的调用，
// 让模型用已有信息给出最终结论；用于预算耗尽与工具循环中止。
func (e *ReasoningEngine) finalAnswerWithoutTools(
	ctx context.Context, pp plannerPrompt, sourceMessageID, notice, reason, errLabel string,
) error {
	e.runtime.appendSystemHistory(notice)
	resp, err := e.callPlanner(ctx, pp, false)
	if err != nil {
		return fmt.Errorf("%s: %w", errLabel, err)
	}
	if e.guardLeakResponse(resp) {
		e.handleLeakBlocked(sourceMessageID, "final")
		return nil
	}
	text := strings.TrimSpace(resp.Content)
	if text != "" && !IsRunawayRepetition(text) {
		e.sendReply(text, replyIntent{SourceMessageID: sourceMessageID})
	}
	if reason != "" {
		e.runtime.scheduler.RecordCycleResult(reason, false, e.runtime.IsGroupChat(), false)
	}
	return nil
}

// handleLeakBlocked 处理系统提示泄漏保护命中的回合：记录、结算调度结果，
// 并只向用户发送通用兜底回复，泄漏内容不会进入投递或记忆。
func (e *ReasoningEngine) handleLeakBlocked(sourceMessageID, phase string) {
	e.runtime.log.Warnf("%s 模型输出包含系统提示泄漏标记，已拦截本回合（%s）", e.runtime.LogPrefix(), phase)
	e.runtime.scheduler.RecordCycleResult("leak_guard", false, e.runtime.IsGroupChat(), false)
	_ = e.sendReply(LeakGuardFallbackReply, replyIntent{SourceMessageID: sourceMessageID})
}

// sendReply 把回复文本真正发送到当前会话。
//
// 这是拟人链路的最后一公里：planner 产出文本后必须经 contracts.Sender
// 投递，否则用户永远收不到消息。发送失败不中断推理循环，但会以 reply 工具结果
// 进入下一轮延迟队列，让模型知道失败类别、分段进度与是否允许重发。
//
// ⚠️ 去重键与引用目标是**两件事**（replyIntent）：
//   - 去重键 = **Runtime 已知的来源消息 ID**（模型改不了）
//     ⇒ 同一条来源消息只发一次（适配器重发 / 重连重放 / 回合重入都不会重复回）；
//   - 引用目标 = **模型给的 msg_id** ⇒ 只决定平台上引用哪条消息。
//
// 老实现把两者都取模型的 msg_id，于是直出文本路径（没有 msg_id）
// 完全不去重 —— 详见 replyIntent 的注释。
//
// 守嘴：发送前经过 DiscretionGuard 检查——群里如果出现受限内容
// （原样引用私密内容），替换为安全的兜底话术。
func (e *ReasoningEngine) sendReply(text string, intent replyIntent) contracts.DeliveryOutcome {
	// ⚠️ **回合级打断的安全点 ③**：发送前最后一道闸 ✓ ——
	// 中途被打断（模型已经在跑）⇒ **这条回复不该发出去** ✓。
	//
	// ⚠️ **闸门里不清位** ✓ —— 清位是**回合收尾**的职责 ✓
	//（清早了 ⇒ 后续的工具调用又继续跑 ✗✗ ⇒ 「打断」就只挡了最后一句 ✗）。
	if reason, interrupted := e.runtime.interruptReason(); interrupted {
		e.runtime.log.Infof("%s 回合已被中断，回复未发送：%s", e.runtime.LogPrefix(), reason)
		// 让模型知道**为什么没发出去** ✓ —— 否则它会以为是自己没调成功 ⇒ 反复重试 ✗（白烧轮次 ✗）。
		e.runtime.appendSystemHistory("（本回合已被中断，不再发送回复）")
		return contracts.DeliveryOutcome{Kind: contracts.DeliverySkipped, Reason: "回合已中断"}
	}

	// 系统提示泄漏保护：即使走 reply 工具直发，也不允许把隐藏 canary 发出去。
	if e.runtime.ContainsLeak(text) {
		e.runtime.log.Warnf("%s 回复包含系统提示泄漏标记，已替换为兜底回复", e.runtime.LogPrefix())
		text = LeakGuardFallbackReply
	}

	e.runtime.mu.Lock()
	sender := e.runtime.sender
	dispatcher := e.runtime.dispatcher
	sessionID := e.runtime.opts.SessionID
	isGroup := e.runtime.opts.IsGroupChat
	guard := e.runtime.discretionGuard
	// 记录本轮助手输出，供回合结束时写入记忆（SyncTurn）。
	e.runtime.lastAssistantReply = text
	e.runtime.mu.Unlock()

	// 守嘴检查（只在群聊生效）。
	if guard != nil {
		safe, blocked := guard.Check(isGroup, text)
		if blocked {
			e.runtime.log.Warnf("%s 守嘴检查拦截：回复包含受限内容", e.runtime.LogPrefix())
			text = safe
		}
	}

	if sender == nil {
		e.runtime.log.Warnf("%s 发送器未注入，回复丢失: %s", e.runtime.LogPrefix(), truncateForLog(text))
		outcome := contracts.DeliveryOutcome{Kind: contracts.DeliveryFailedDefinite, Reason: "没有可用的发送器"}
		e.runtime.appendToolResultToHistory("reply", formatDeliveryFailureForModel(outcome))
		return outcome
	}

	// 走投递器：守住两条规则 ——
	//   - 同一条来源消息**只回一次**（适配器重发 / 重连重放 / 回合重入都不会重复回）；
	//   - 会话已关停就**跳过**（不再产生僵尸回复与错误风暴）。
	// 规则实现在 internal/chat/replyer 里（那边有测试钉住），这里只做适配。
	//
	// dispatcher 为 nil 只可能发生在发送器尚未经 SetSender 注入时 —— 那时退回直发。
	if dispatcher != nil {
		// 去重键走 intent.dedupKey()（来源消息 ID 优先，回退到引用目标），
		// 引用目标单独传 replyTo ⇒ 平台引用照旧，去重不再受模型填错 msg_id 影响。
		outcome, err := dispatcher.Dispatch(
			context.Background(), sessionID, intent.dedupKey(), text, intent.QuoteTarget,
		)
		if err != nil {
			// 原始错误先脱敏再进日志；模型只拿到结构化回执。
			e.runtime.log.Errorf("%s 发送回复失败: %s（投递判定: %s）",
				e.runtime.LogPrefix(), contracts.RedactSensitive(err.Error()), outcome.Kind)
		}
		if outcome.Failed() {
			// 失败进入下一轮工具结果队列；可能已送达时 dispatcher 会保留去重占位。
			e.runtime.appendToolResultToHistory("reply", formatDeliveryFailureForModel(outcome))
			return outcome
		}
		if outcome.Kind != contracts.DeliverySent {
			e.runtime.log.Infof("%s 跳过回复（%s）", e.runtime.LogPrefix(), outcome.Reason)
			return outcome
		}
		e.runtime.log.Infof("%s 已回复: %s", e.runtime.LogPrefix(), truncateForLog(text))
		return outcome
	}

	// 直发兜底路径（dispatcher 未注入时的退化路径）。
	//
	// ⚠️ 这里**必须读结构化的投递结果**：失败时上层要分得出
	// "确定没送到"（可重发）与"可能已送到"（重发会让用户收到两条）。
	// 只看 error 文本 ⇒ 这条路径上部分投递的信息会丢。
	components := []message.Component{&message.TextComponent{Text: text}}
	opts := contracts.OutboundOptions{ReplyTo: intent.QuoteTarget}
	if _, err := sender.Send(context.Background(), sessionID, components, opts); err != nil {
		outcome := classifyDirectSendOutcome(err)
		e.runtime.log.Errorf("%s 发送回复失败: %s（投递判定: %s）",
			e.runtime.LogPrefix(), contracts.RedactSensitive(err.Error()), outcome.Kind)
		e.runtime.appendToolResultToHistory("reply", formatDeliveryFailureForModel(outcome))
		return outcome
	}
	e.runtime.log.Infof("%s 已回复: %s", e.runtime.LogPrefix(), truncateForLog(text))
	return contracts.DeliveryOutcome{Kind: contracts.DeliverySent}
}

// classifyDirectSendOutcome 从直发路径的错误里取出结构化的投递结果。
//
// 错误可能已经带了 contracts.DeliveryError（平台层/投递层包装过）⇒ 直接采用；
// 否则交给共享分类器做文本启发式判定（fail closed ⇒ 不重复送达）。
func classifyDirectSendOutcome(err error) contracts.DeliveryOutcome {
	if outcome, ok := contracts.DeliveryOutcomeOf(err); ok && outcome.Kind != "" {
		return outcome
	}
	return contracts.ClassifyDeliveryError(err)
}

func truncateForLog(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= 60 {
		return string(r)
	}
	return string(r[:60]) + "..."
}

// ingestMessageToHistory 把一条入站消息转为上下文历史条目。
func (e *ReasoningEngine) ingestMessageToHistory(ctx context.Context, msg *message.SessionMessage) error {
	visibleText := wzaiCtx.BuildSessionMessageVisibleText(msg, nil, true)
	plainText := visibleText
	if msg.ProcessedPlainText != nil {
		plainText = *msg.ProcessedPlainText
	}
	sourceKind := wzaiCtx.SourceUser
	if msg.IsNotify {
		return nil // 通知消息不计入上下文
	}
	historyMsg := &wzaiCtx.SessionBackedMessage{
		ContentMessage: wzaiCtx.ContentMessage{
			RawMessage:  wzaiCtx.MessageSequence{Components: componentsOrNil(msg)},
			VisibleText: visibleText,
			TS:          msg.Timestamp,
			MessageID:   msg.MessageID,
			SourceKind:  sourceKind,
		},
		Original: &wzaiCtx.SessionMessageRef{
			MessageID:    msg.MessageID,
			SessionID:    msg.SessionID,
			Platform:     msg.Platform,
			UserID:       msg.MessageInfo.UserInfo.UserID,
			UserNickname: msg.MessageInfo.UserInfo.UserNickname,
			UserCardname: cardnameOr(msg.MessageInfo.UserInfo.UserCardname),
			GroupID:      groupIDOr(msg.MessageInfo.GroupInfo),
			ReceivedAt:   msg.ReceivedAt,
		},
	}
	_ = plainText
	e.runtime.mu.Lock()
	e.runtime.chatHistory = append(e.runtime.chatHistory, historyMsg)
	e.runtime.mu.Unlock()
	return nil
}

// callPlanner 调用 planner 模型。
// plannerPrompt 是一个回合内保持不变的提示词注入块。
//
// 构建一次、每轮复用：这样同一回合里每次请求的前缀逐字节一致，
// 提供方的前缀缓存才能命中（Hermes 的 prompt-cache 不变量）。
type plannerPrompt struct {
	memory string
	tools  string
	skills string
	// system 是带隐藏 canary 的系统提示，整个回合内保持不变。
	system string
}

// buildPlannerPrompt 在回合开始时构建注入块。
func (e *ReasoningEngine) buildPlannerPrompt(ctx context.Context) plannerPrompt {
	e.runtime.mu.RLock()
	history := e.runtime.chatHistory
	e.runtime.mu.RUnlock()

	pp := plannerPrompt{system: e.runtime.plannerSystemPrompt()}
	// 注入长期记忆 + 笔记（启发式召回，对应 memoryinject 语义）。
	pp.memory = e.buildMemoryInjection(ctx, history)
	// 注入内置工具清单与使用说明，让模型能真的调用工具。
	if e.runtime.toolsAvailable() {
		pp.tools = e.runtime.toolsPromptBlock()
	}
	// 注入技能索引（渐进式披露：索引在提示词，正文由 skill_view 按需读取）。
	pp.skills = e.runtime.skillsPromptBlock()
	return pp
}

// callPlanner 调用一次 planner 模型。
//
// withTools=false 用于预算耗尽后的宽限收尾调用：此时不再给工具，
// 逼模型直接输出文字结论。
func (e *ReasoningEngine) callPlanner(ctx context.Context, pp plannerPrompt, withTools bool) (*llm.ChatResponse, error) {
	// 外接 Planner 路由：仅当 planner_enabled 且当前会话在 planner_sessions 中生效。
	// 未启用时保持原有内置 Planner 路径；启用后连接失败直接报错、不回退本体 Planner。
	if e.runtime.ExternalPlannerEnabled() {
		return e.callExternalPlanner(ctx, pp, withTools)
	}
	manager := e.runtime.llm
	if manager == nil {
		return nil, fmt.Errorf("模型管理器未注入")
	}

	e.runtime.mu.RLock()
	history := e.runtime.chatHistory
	e.runtime.mu.RUnlock()

	systemPrompt := pp.system
	if systemPrompt == "" {
		systemPrompt = e.runtime.plannerSystemPrompt()
	}
	messages := buildPlannerMessages(history, systemPrompt)

	if pp.memory != "" {
		messages = append(messages, llm.ContentMessage{
			Role:  llm.RoleSystem,
			Parts: []llm.Part{llm.TextPart(pp.memory)},
		})
	}
	if pp.tools != "" {
		messages = append(messages, llm.ContentMessage{
			Role:  llm.RoleSystem,
			Parts: []llm.Part{llm.TextPart(pp.tools)},
		})
	}
	if pp.skills != "" {
		messages = append(messages, llm.ContentMessage{
			Role:  llm.RoleSystem,
			Parts: []llm.Part{llm.TextPart(pp.skills)},
		})
	}
	if extra := e.runtime.groupPromptExtra(); extra != "" {
		messages = append(messages, llm.ContentMessage{
			Role:  llm.RoleSystem,
			Parts: []llm.Part{llm.TextPart(extra)},
		})
	}
	req := &llm.ChatRequest{
		Messages: messages,
	}
	if withTools && e.runtime.toolsAvailable() {
		req.Tools = e.runtime.allToolOptions()
		req.ToolChoice = "auto"
	}
	ctx = e.runtime.modelOverrideContext(ctx)
	resp, _, err := manager.CompleteWithQuality(ctx, "planner", req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// usageOrNil 返回响应里的用量指针；全零视为提供方未返回用量。
func usageOrNil(resp *llm.ChatResponse) *llm.Usage {
	if resp == nil || resp.Usage.TotalTokens == 0 && resp.Usage.PromptTokens == 0 && resp.Usage.CompletionTokens == 0 {
		return nil
	}
	usage := resp.Usage
	return &usage
}

// buildMemoryInjection 检索长期记忆 + 笔记并拼装注入文本。
//
// 查询词取最近几条可见消息的拼接（截断）。检索失败时静默返回空串——
// 记忆召回是增强，不能阻塞对话主链路。
//
// 优先走 provider.Prefetch 快路径（后台召回 + LRU 缓存，近乎瞬时）；
// provider 未命中或未注入时回退到既有的 memoryRecall 路径。
//
// 守嘴：ctx 里带上当前发言场合（visibility.Audience），所有召回路径
// 按它过滤——群聊场合召回不到私聊内容。
func (e *ReasoningEngine) buildMemoryInjection(ctx context.Context, history []wzaiCtx.Message) string {
	if len(history) == 0 || e.runtime.groupMemoryDisabledForGroup() {
		return ""
	}
	e.runtime.mu.RLock()
	recall := e.runtime.memoryRecall
	prov := e.runtime.memoryProvider
	sessionID := e.runtime.opts.SessionID
	e.runtime.mu.RUnlock()

	if recall == nil && prov == nil {
		return ""
	}

	// 把当前场合挂到 context：召回链路的每一层都据此过滤。
	//
	// 场合必须带上“当前说话人”——归属判定（这是不是你的私事）
	// 依赖它，群里说话人会变，每条消息都要重新取。
	ctx = visibility.WithAudience(ctx, e.runtime.CurrentAudience())

	var queryParts []string
	start := len(history) - 3
	if start < 0 {
		start = 0
	}
	for _, m := range history[start:] {
		if text := m.ProcessedPlainText(); text != "" {
			queryParts = append(queryParts, text)
		}
	}
	if len(queryParts) == 0 {
		return ""
	}
	query := strings.Join(queryParts, " ")
	if runes := []rune(query); len(runes) > 200 {
		query = string(runes[:200])
	}

	// 快路径：provider 已在上轮预热缓存，命中即返回。
	if prov != nil {
		if block, err := prov.Prefetch(ctx, query, sessionID); err == nil && block != "" {
			return block
		}
		// 未命中：为下一轮预热（后台召回），本轮回退到旧路径。
		prov.QueuePrefetch(query, sessionID)
	}

	if recall == nil {
		return ""
	}
	hits, err := recall(ctx, query, 5)
	if err != nil || len(hits) == 0 {
		return ""
	}
	return FormatMemoryInjection(hits, e.runtime.IsGroupChat())
}

// FormatMemoryInjection 把召回结果渲染成注入块。
//
// 守嘴机制（两轴模型）的关键：把「可引用」与「知道但不可引用」分开呈现，
// 并明确告诉模型怎么处理后者。这样它：
//   - 不会矢口否认（不失忆——它确实知道）；
//   - 不会照实复述（不漏嘴）。
//
// 群里被问到私聊内容时，正确的反应是“这个我们私下聊过”或自然转移话题，
// 而不是“我不知道”。
func FormatMemoryInjection(items []MemoryRecallItem, isGroup bool) string {
	quotable := make([]string, 0, len(items))
	restricted := make([]string, 0, len(items))
	ownRestricted := make([]string, 0, len(items))
	for _, item := range items {
		content := strings.TrimSpace(item.Content)
		if content == "" {
			continue
		}
		switch {
		case item.Quotable:
			quotable = append(quotable, content)
		case item.Own:
			// 是当前说话人自己的私事：可以确认存在，但不能说内容。
			ownRestricted = append(ownRestricted, content)
		default:
			restricted = append(restricted, content)
		}
	}
	if len(quotable) == 0 && len(restricted) == 0 && len(ownRestricted) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("【内部参考——长期记忆与笔记】\n")
	if len(quotable) > 0 {
		b.WriteString("以下是你记得的内容，可以用来理解上下文，但不要机械地原文复述：\n")
		for _, content := range quotable {
			fmt.Fprintf(&b, "- %s\n", content)
		}
	}
	if len(restricted) > 0 {
		if len(quotable) > 0 {
			b.WriteString("\n")
		}
		b.WriteString("【以下内容你心里知道，但当前场合不能说出来】\n")
		b.WriteString("规则：\n")
		if isGroup {
			b.WriteString("1. 这是别人私下告诉你的、或在别的私聊里说过的内容，绝不能在群里复述具体内容；\n")
			b.WriteString("2. 有人问起时，不要说“我不知道”——你知道。应当自然地说“这个我们私下聊过”" +
				"“这个不方便在这儿说”，或把话题引到公开可说的部分；\n")
			b.WriteString("3. 也不要暗示内容来自私聊、或提到“有人私下说过”这类泄密线索；\n")
		} else {
			b.WriteString("1. 这些内容来自其它私聊或别的场合，同样不要在当前对话里复述具体内容；\n")
			b.WriteString("2. 如果用户问起，可以说“这个我们之前聊过”，但不要把原话搬出来；\n")
			b.WriteString("3. 只用它们来调整你的语气与判断（知道对方在意什么、什么不能碰）。\n")
		}
		for _, content := range restricted {
			fmt.Fprintf(&b, "- %s\n", content)
		}
	}
	if len(ownRestricted) > 0 {
		if len(quotable) > 0 || len(restricted) > 0 {
			b.WriteString("\n")
		}
		b.WriteString("【以下是你自己之前私下说的事，当前场合不能复述内容】\n")
		b.WriteString("规则：\n")
		if isGroup {
			b.WriteString("1. 这是当前说话人自己私下告诉你的，他本人就在场——可以自然地确认" +
				"“这个我们私下聊过”，不显得失忆；\n")
			b.WriteString("2. 但具体内容（细节、原话、涉及第三方的事）仍然不要说，让对方私下再问你；\n")
		} else {
			b.WriteString("1. 这些是你自己之前在别的场合说的事，不要在这里复述原话；\n")
			b.WriteString("2. 需要呼应时只需点出“这个我们之前聊过”。\n")
		}
		for _, content := range ownRestricted {
			fmt.Fprintf(&b, "- %s\n", content)
		}
	}
	return b.String()
}

// syncTurnToMemory 把本轮对话交给 provider 异步落库（回合结束时调用）。
//
// 只走 provider.SyncTurn 的有界队列：绝不阻塞推理主链路；
// provider 未注入或本回合没有助手输出时静默跳过。
func (e *ReasoningEngine) syncTurnToMemory(ctx context.Context) {
	e.runtime.mu.RLock()
	prov := e.runtime.memoryProvider
	user := e.runtime.lastUserText
	assistant := e.runtime.lastAssistantReply
	sessionID := e.runtime.opts.SessionID
	e.runtime.mu.RUnlock()
	if prov == nil || (strings.TrimSpace(user) == "" && strings.TrimSpace(assistant) == "") {
		return
	}
	if err := prov.SyncTurn(ctx, user, assistant, sessionID, nil); err != nil {
		e.runtime.log.Warnf("%s 写入记忆失败: %v", e.runtime.LogPrefix(), err)
	}
}

// executeToolCalls 执行一轮工具调用，返回是否应停止循环、是否进入工具循环收尾。
//
// 真实执行路径：
//   - reply / send_emoji：经 contracts.Sender 真正投递到平台；
//   - stop / wait：控制循环节奏；
//   - 其余工具（query_memory / note_* / 电脑沙盒 / 子代理）：
//     委托 runtime 的统一工具执行器，结果作为 tool 消息回传下一轮 planner。
//
// 每次执行前先过 ToolLoopGuard：同一工具 + 同一参数连续重复时不重复执行，
// 而是把“为什么没执行”回传给模型，让它换做法；连续重复超过上限时返回
// giveUp=true，由调用方做一次无工具的收尾回答。
func (e *ReasoningEngine) executeToolCalls(
	ctx context.Context, calls []llmToolCall, guard *ToolLoopGuard, sourceMessageID string,
) (stop bool, giveUp bool, used []string, err error) {
	used = make([]string, 0, len(calls))
	for _, call := range calls {
		if guard != nil {
			allow, notice, abort := guard.Observe(call.Name, call.Args)
			if !allow {
				e.runtime.log.Warnf("%s 工具循环守卫拦截 %s: %s", e.runtime.LogPrefix(), call.Name, notice)
				if abort {
					return false, true, used, nil
				}
				e.runtime.appendToolResultToHistory(call.Name, notice)
				continue
			}
		}
		e.runtime.log.Infof("%s 执行工具 %s", e.runtime.LogPrefix(), call.Name)
		used = append(used, call.Name)
		switch call.Name {
		case "reply":
			// 取出回复文本并真正发送。
			text := firstString(call.Args, "reply_reference", "msg", "text", "content")
			if text == "" {
				e.runtime.log.Warnf("%s reply 缺少文本参数", e.runtime.LogPrefix())
				continue
			}
			// 退化重复守卫同样覆盖工具回复路径。
			if IsRunawayRepetition(text) {
				e.runtime.log.Warnf("%s reply 文本被判定为重复循环，已拦截（长度 %d）", e.runtime.LogPrefix(), len(text))
				return true, false, used, nil
			}
			// 引用目标 = 模型给的 msg_id —— **只**决定平台上引用哪条消息，
			// 不参与去重判定（去重键见 replyIntent）。
			replyTo := firstString(call.Args, "msg_id")
			outcome := e.sendReply(text, replyIntent{
				SourceMessageID: sourceMessageID,
				QuoteTarget:     replyTo,
				// 显式的「补充回复」出口：模型说明这是对同一条消息的追加发言
				// ⇒ 走**独立记账**，不被常规回复的去重键挡掉。
				// 上游 MaiBot 允许这种补充（reply.py:497-502 查到之前回过
				// 只是提醒、不拦下），这条能力不能被去重裁掉。
				Supplementary: firstBool(call.Args, "supplement", "reply_supplement"),
			})
			if outcome.Kind == contracts.DeliverySent {
				e.runtime.scheduler.RecordReply()
			}
			return true, false, used, nil
		case "stop":
			e.runtime.scheduler.RecordCycleResult("tool_stop_after_execution", IsIdleCycleReason("tool_stop_after_execution"), e.runtime.IsGroupChat(), false)
			return true, false, used, nil
		case "wait":
			e.runtime.scheduler.RecordCycleResult("tool_pause:wait", IsIdleCycleReason("tool_pause:wait"), e.runtime.IsGroupChat(), false)
			return true, false, used, nil
		default:
			// 其余工具走统一执行器（内存/笔记/电脑/子代理等），
			// 结果存入 ToolResultStore 并回灌历史，让 planner 看到结果后继续推理。
			result := e.runtime.executeBuiltinTool(ctx, call.Name, call.Args)
			e.runtime.appendToolResultToHistory(call.Name, result)
		}
	}
	return false, false, used, nil
}

// firstString 依次取参数里的第一个非空字符串。
func firstString(args map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := args[key]; ok {
			if s, isStr := v.(string); isStr && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

// firstBool 依次取参数里的第一个布尔真值。
//
// 兼容模型把布尔写成字符串（"true"/"1"）的情况——不同提供方的
// function-call 参数序列化不完全一致。
func firstBool(args map[string]any, keys ...string) bool {
	for _, key := range keys {
		v, ok := args[key]
		if !ok {
			continue
		}
		switch tv := v.(type) {
		case bool:
			if tv {
				return true
			}
		case string:
			if s := strings.ToLower(strings.TrimSpace(tv)); s == "true" || s == "1" || s == "yes" {
				return true
			}
		case float64:
			if tv != 0 {
				return true
			}
		}
	}
	return false
}

// llmToolCall 是从模型响应解析出的工具调用。
type llmToolCall struct {
	ID   string
	Name string
	Args map[string]any
}

// parseToolCalls 从 ChatResponse 解析工具调用。
func parseToolCalls(resp *llm.ChatResponse) []llmToolCall {
	out := make([]llmToolCall, 0, len(resp.ToolCalls))
	for _, tc := range resp.ToolCalls {
		args := map[string]any{}
		if len(tc.Arguments) > 0 {
			// 忽略解析错误，使用空 map 兜底。
			_ = unmarshalArgs(tc.Arguments, &args)
		}
		out = append(out, llmToolCall{ID: tc.ID, Name: tc.Name, Args: args})
	}
	return out
}

// buildPlannerMessages 把 wzai 历史转为 llm.ContentMessage 列表。
// systemPrompt 为带隐藏 canary 的系统提示；为空时使用基础提示。
func buildPlannerMessages(history []wzaiCtx.Message, systemPrompt string) []llm.ContentMessage {
	if strings.TrimSpace(systemPrompt) == "" {
		systemPrompt = plannerBaseSystemPrompt
	}
	out := make([]llm.ContentMessage, 0, len(history)+1)
	out = append(out, llm.SystemText(systemPrompt))
	for _, msg := range history {
		role := llm.Role(msg.Role())
		if role == "" {
			role = llm.RoleUser
		}
		text := msg.ProcessedPlainText()
		if text == "" {
			continue
		}
		out = append(out, llm.ContentMessage{Role: role, Parts: []llm.Part{llm.TextPart(text)}})
	}
	return out
}

// componentsOrNil 从 SessionMessage 提取组件列表。
func componentsOrNil(msg *message.SessionMessage) []message.Component {
	if msg.RawMessage == nil {
		return nil
	}
	return msg.RawMessage.Components
}

func cardnameOr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func groupIDOr(g *message.GroupInfo) string {
	if g == nil {
		return ""
	}
	return g.GroupID
}
