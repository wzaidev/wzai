package app

// 本文件实现“复盘”的执行端：把复盘任务派发给一个独立的审查子代理。
//
// 对应 Hermes agent/review_engine.py 的 start_review：派生独立、全权限的
// 背景子代理审查最近工作，结果像普通异步委派一样回到原会话。
//
// 与普通 subagent 工具的区别：
//   - 普通 subagent 是“帮我干活”，结论直接作为工具结果回给 planner；
//   - 复盘是“审查工作”，结论走延迟队列回到会话，
//     并且审查者拥有完整工具集（含电脑沙盒），能真的去查证。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/maisaka"
	"github.com/maibot/maibot/internal/maisaka/subagent"
	"github.com/maibot/maibot/internal/skills"
)

// reviewMaxRounds 是复盘子代理的最大轮数。
//
// 比普通子代理多给几轮：审查者要查证、要读代码、要跑测试。
const reviewMaxRounds = 8

// reviewRunner 实现 maisaka.ReviewRunner。
type reviewRunner struct {
	mgr      *llm.Manager
	llmTools []llm.ToolOption
	env      subagentEnv
	onFinish SubAgentFinishedHook
	seq      atomic.Uint64
	// taskSlot 是模型档位（复盘用好模型，用户明确要求）。
	taskSlot string
}

// newReviewRunner 构造复盘执行器。
func newReviewRunner(mgr *llm.Manager, llmTools []llm.ToolOption, env subagentEnv,
	onFinish SubAgentFinishedHook) *reviewRunner {
	return &reviewRunner{mgr: mgr, llmTools: llmTools, env: env, onFinish: onFinish}
}

// RunReview 派发一次复盘。
//
// 审查者在独立上下文里运行（不污染主会话历史），结论通过 onFinish
// 回调进入延迟队列，作为下一轮的新消息回到会话。
func (r *reviewRunner) RunReview(ctx context.Context, goal, brief string) (string, bool, error) {
	if r == nil || r.mgr == nil {
		return "", false, fmt.Errorf("模型管理器未注入")
	}
	if strings.TrimSpace(brief) == "" {
		return "", false, fmt.Errorf("复盘任务为空")
	}

	// 审查者拥有完整工具集（能真的去查证），但不能 reply/subagent。
	available := make([]llm.ToolOption, 0, len(r.llmTools))
	for _, t := range r.llmTools {
		switch t.Name {
		case "subagent", "reply", "stop":
			continue
		}
		available = append(available, t)
	}
	executor := subagentToolExecutor(available, r.env)

	caller := func(callCtx context.Context, history []string, toolsAvailable bool) (subagent.RoundResult, error) {
		messages := make([]llm.ContentMessage, 0, len(history)+1)
		messages = append(messages, llm.SystemText(
			"你是一个独立的高级审查者，正在复盘一段对话里呈现的工作。\n"+
				"你的审查结论会回到原对话，因此要具体、可执行、不软化问题。"))
		for _, h := range history {
			messages = append(messages, llm.UserText(h))
		}
		req := &llm.ChatRequest{Messages: messages}
		if toolsAvailable && len(available) > 0 {
			req.Tools = available
			req.ToolChoice = "auto"
		}
		resp, _, err := r.mgr.CompleteWithQuality(callCtx, r.slot(), req)
		if err != nil {
			return subagent.RoundResult{}, err
		}
		round := subagent.RoundResult{Content: resp.Content}
		for _, tc := range resp.ToolCalls {
			args := map[string]any{}
			if len(tc.Arguments) > 0 {
				_ = json.Unmarshal(tc.Arguments, &args)
			}
			round.ToolCalls = append(round.ToolCalls, subagent.ToolCall{
				CallID: tc.ID, FuncName: tc.Name, Args: args,
			})
		}
		return round, nil
	}

	conclusion, _ := subagent.RunRounds(ctx, brief, reviewMaxRounds, caller, executor)
	if strings.TrimSpace(conclusion) == "" {
		return "", false, fmt.Errorf("复盘没有产出结论")
	}
	if r.onFinish != nil {
		r.onFinish(fmt.Sprintf("review-%d", r.seq.Add(1)), conclusion)
	}
	return conclusion, false, nil
}

// slot 返回复盘使用的模型档位。
//
// 用户主动复盘值得用好模型（planner）；可通过 [auxiliary] review 覆盖。
func (r *reviewRunner) slot() string {
	if r.taskSlot != "" {
		return r.taskSlot
	}
	if r.mgr != nil {
		return r.mgr.AuxiliaryTaskSlot(config.AuxiliaryReview, "planner")
	}
	return "planner"
}

var _ maisaka.ReviewRunner = (*reviewRunner)(nil)

// selfReviewRunner 实现 maisaka.SelfReviewRunner：回合后自动沉淀经验。
//
// 对应 Hermes agent/background_review.py：每轮结束后 fork 一个独立 agent
// 重放这轮对话，问它有没有值得沉淀的记忆/技能，并直接写进存储。
//
// 与 reviewRunner 的区别：
//   - reviewRunner 是**用户主动**要求审查（.human review）；
//   - selfReviewRunner 是**每轮自动**回顾并沉淀。
type selfReviewRunner struct {
	mgr      *llm.Manager
	llmTools []llm.ToolOption
	env      subagentEnv
	// taskSlot 是模型档位（自我复盘用便宜档位）。
	taskSlot string
}

// newSelfReviewRunner 构造自我复盘执行器。
func newSelfReviewRunner(mgr *llm.Manager, llmTools []llm.ToolOption, env subagentEnv) *selfReviewRunner {
	return &selfReviewRunner{mgr: mgr, llmTools: llmTools, env: env}
}

// RunSelfReview 跑一次自我复盘并让复盘者把经验写进技能库/笔记。
//
// 复盘者拥有 skill_* 与 note_* 写入能力，但不给 reply/subagent/电脑沙盒：
// 它只负责沉淀，不负责说话或干活。
func (r *selfReviewRunner) RunSelfReview(ctx context.Context, transcript string) (string, error) {
	if r == nil || r.mgr == nil {
		return "", fmt.Errorf("模型管理器未注入")
	}
	if strings.TrimSpace(transcript) == "" {
		return "", fmt.Errorf("没有可复盘的对话")
	}

	allowed := make(map[string]struct{}, len(maisaka.SelfReviewTools()))
	for _, name := range maisaka.SelfReviewTools() {
		allowed[name] = struct{}{}
	}
	available := make([]llm.ToolOption, 0, len(allowed))
	for _, t := range r.llmTools {
		if _, ok := allowed[t.Name]; ok {
			available = append(available, t)
		}
	}
	executor := subagentToolExecutor(available, r.env)

	task := maisaka.SelfReviewBrief + "\n\n--- 本轮对话 ---\n" + transcript
	caller := func(callCtx context.Context, history []string, toolsAvailable bool) (subagent.RoundResult, error) {
		messages := make([]llm.ContentMessage, 0, len(history)+1)
		messages = append(messages, llm.SystemText(
			"你在做一次会话后的经验沉淀回顾。你的目标是找出这一轮里值得长期记住的东西，"+
				"并直接写进技能库或笔记。不要回复用户，只做沉淀。"))
		for _, h := range history {
			messages = append(messages, llm.UserText(h))
		}
		req := &llm.ChatRequest{Messages: messages}
		if toolsAvailable && len(available) > 0 {
			req.Tools = available
			req.ToolChoice = "auto"
		}
		resp, _, err := r.mgr.CompleteWithQuality(callCtx, r.slot(), req)
		if err != nil {
			return subagent.RoundResult{}, err
		}
		round := subagent.RoundResult{Content: resp.Content}
		for _, tc := range resp.ToolCalls {
			args := map[string]any{}
			if len(tc.Arguments) > 0 {
				_ = json.Unmarshal(tc.Arguments, &args)
			}
			round.ToolCalls = append(round.ToolCalls, subagent.ToolCall{
				CallID: tc.ID, FuncName: tc.Name, Args: args,
			})
		}
		return round, nil
	}

	conclusion, _ := subagent.RunRounds(ctx, task, selfReviewMaxRounds, caller, executor)
	return strings.TrimSpace(conclusion), nil
}

// slot 返回自我复盘使用的模型档位。
//
// 省钱要点：自我复盘是后台任务，默认用便宜的 "utils" 档位；
// 可通过 [auxiliary] self_review 覆盖。
func (r *selfReviewRunner) slot() string {
	if r.taskSlot != "" {
		return r.taskSlot
	}
	if r.mgr != nil {
		return r.mgr.AuxiliaryTaskSlot(config.AuxiliarySelfReview, "utils")
	}
	return "utils"
}

// selfReviewMaxRounds 是自我复盘子代理的最大轮数。
//
// 比普通子代理少：复盘只需读对话 + 写 1~2 处沉淀，不必反复查证。
const selfReviewMaxRounds = 4

var _ maisaka.SelfReviewRunner = (*selfReviewRunner)(nil)

// skillConsolidatorAdapter 把 skills.Service 适配为 maisaka.SkillConsolidator。
//
// 放在 app 层是为了让 maisaka 不依赖 skills 包（maisaka 是内核，skills 是能力）。
type skillConsolidatorAdapter struct {
	svc *skills.Service
}

// ConsolidateSkills 实现 maisaka.SkillConsolidator。
func (a skillConsolidatorAdapter) ConsolidateSkills(dryRun bool, maxMerges int) (string, error) {
	if a.svc == nil {
		return "", fmt.Errorf("技能服务未启用")
	}
	report, err := a.svc.Consolidate(skills.ConsolidateOptions{
		DryRun:    dryRun,
		MaxMerges: maxMerges,
	}, nil)
	if err != nil {
		return "", err
	}
	return report.Summary(), nil
}

var _ maisaka.SkillConsolidator = skillConsolidatorAdapter{}
