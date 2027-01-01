package wzai

// 本文移植 AmritaCore 的 cookie leak guard 思路：
//   - 每个 Runtime 生成一个随机 canary，并以 <HIDDEN> 标签藏在系统提示中；
//   - 模型的正文与推理内容都会扫描该 canary，命中即阻断本回合，防止
//     提示注入或模型自曝系统提示导致 canary / 系统内容外泄；
//   - 命中后清空 response 的 content/reasoning/tool_calls，使泄漏文本不会
//     进入投递、记忆同步或后续上下文。
//
// 注意：当前 planner 调用为非流式聚合；若以后接入增量流式回调，已发给消费方
// 的 chunk 无法撤回，仍应在每个 chunk 输出前检查 canary。

import (
	"crypto/rand"
	"strings"

	"github.com/maibot/maibot/internal/llm"
)

const (
	leakCanaryLength = 16
	// LeakGuardFallbackReply 是命中泄漏保护后发送给用户的通用兜底回复。
	LeakGuardFallbackReply = "抱歉，刚才的回复触发了安全保护，请重试。"
	leakHiddenOpen         = "\n<HIDDEN>"
	leakHiddenClose        = "</HIDDEN>"
)

const leakCanaryAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// newLeakCanary 生成随机 []A-Za-z0-9 标记；随机源失败时返回空串（关闭保护）。
func newLeakCanary() string {
	buf := make([]byte, leakCanaryLength)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	out := make([]byte, leakCanaryLength)
	for i, b := range buf {
		out[i] = leakCanaryAlphabet[int(b)%len(leakCanaryAlphabet)]
	}
	return string(out)
}

// plannerSystemPrompt 返回带隐藏 canary 的系统提示。
//
// 与 AmritaCore 的 PROMPT_TEMPLATE 一样，canary 放在 <HIDDEN> 标签里；
// 正常模型不会复述它，而泄漏系统提示的模型会把标签连同 canary 一起输出。
func (rt *Runtime) plannerSystemPrompt() string {
	if rt == nil {
		return plannerBaseSystemPrompt
	}
	rt.mu.RLock()
	enabled := rt.leakGuardEnabled
	canary := rt.leakCanary
	rt.mu.RUnlock()
	if !enabled || canary == "" {
		return plannerBaseSystemPrompt
	}
	return plannerBaseSystemPrompt + leakHiddenOpen + canary + leakHiddenClose
}

// SetLeakGuardCanary 设置当前运行时的泄漏检测 canary（空串表示关闭检测）。
// 主要用于测试或宿主自定义；默认使用随机生成值。
func (rt *Runtime) SetLeakGuardCanary(canary string) {
	if rt == nil {
		return
	}
	canary = strings.TrimSpace(canary)
	rt.mu.Lock()
	rt.leakCanary = canary
	rt.mu.Unlock()
}

// SetLeakGuardEnabled 开关当前运行时的系统提示泄漏保护。
func (rt *Runtime) SetLeakGuardEnabled(enabled bool) {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	rt.leakGuardEnabled = enabled
	rt.mu.Unlock()
}

// ContainsLeak 报告 text 是否包含当前运行时的隐藏 canary。
func (rt *Runtime) ContainsLeak(text string) bool {
	if rt == nil || text == "" {
		return false
	}
	rt.mu.RLock()
	enabled := rt.leakGuardEnabled
	canary := rt.leakCanary
	rt.mu.RUnlock()
	if !enabled || canary == "" {
		return false
	}
	return strings.Contains(text, canary)
}

// guardLeakResponse 检查一次模型响应；命中 canary 时清空敏感内容并返回 true。
//
// 正文和 reasoning 都要检查：推理内容同样会进入历史/后续展示，不能成为绕过
// 系统提示保护的通道。
func (e *ReasoningEngine) guardLeakResponse(resp *llm.ChatResponse) bool {
	if e == nil || e.runtime == nil || resp == nil {
		return false
	}
	if !e.runtime.ContainsLeak(resp.Content) && !e.runtime.ContainsLeak(resp.Reasoning) {
		return false
	}
	resp.Content = ""
	resp.Reasoning = ""
	resp.ToolCalls = nil
	resp.FinishReason = "leak_guard"
	return true
}
