// 本文件实现“守卫模型”（guardian LLM）命令判定，对应 Hermes Agent 的
// tools/approval_smart.py。
//
// 定位：审批门在“规则分级 + 审批模式”都无法自动放行时（ModeAsk 且需要人工），
// 可以先问一次守卫模型：“这条命令在当前工作目录下是否安全？”
//
//	approve  → 直接放行（不打扰人）
//	deny     → 直接拒绝（计入拒绝熔断）
//	escalate → 交回人工审批（默认，最保守）
//
// 设计约束（与 Hermes 一致）：
//   - 完全可选：SmartJudge 为 nil 时审批门跳过该环节；
//   - 永不长时间阻塞：内部强制 5 秒超时，超时/出错一律 escalate；
//   - 只做“建议”，最终解释权仍在人工与硬规则（Blocked 在分级阶段已拒绝，
//     根本不会走到这里）。
package authz

import (
	"context"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/llm"
)

// SmartVerdictKind 是守卫模型的判定结论。
type SmartVerdictKind string

// 守卫模型判定结论常量。
const (
	SmartApprove  SmartVerdictKind = "approve"  // 放行
	SmartDeny     SmartVerdictKind = "deny"     // 拒绝
	SmartEscalate SmartVerdictKind = "escalate" // 交人工（默认）
)

// SmartVerdict 是一次守卫模型判定结果。
type SmartVerdict struct {
	Verdict SmartVerdictKind
	Reason  string
}

// SmartJudge 是守卫模型接口。实现方可以接任意 LLM，也可以写死规则（测试用）。
type SmartJudge interface {
	// JudgeCommand 判定一条命令是否可放行。
	// command 是原始命令字符串，riskReasons 是规则分级给出的风险说明（可能为空）。
	JudgeCommand(ctx context.Context, command, riskReasons string) SmartVerdict
}

// DefaultSmartTimeout 是守卫模型调用的硬超时（对应 Hermes 的短超时策略）。
const DefaultSmartTimeout = 5 * time.Second

// LLMSmartJudge 是基于 internal/llm 的守卫模型实现。
type LLMSmartJudge struct {
	Manager  *llm.Manager
	TaskName string        // 使用的模型任务名（默认 "utils"）
	Timeout  time.Duration // 单次判定超时（默认 5s）
	Workdir  string        // 命令将要执行的工作目录（用于上下文判断）
}

// NewLLMSmartJudge 构造一个守卫模型；manager 为 nil 时返回 nil（审批门据此跳过）。
func NewLLMSmartJudge(manager *llm.Manager, taskName string) *LLMSmartJudge {
	if manager == nil {
		return nil
	}
	if strings.TrimSpace(taskName) == "" {
		taskName = "utils"
	}
	return &LLMSmartJudge{Manager: manager, TaskName: taskName, Timeout: DefaultSmartTimeout}
}

const smartSystemPrompt = `你是命令执行的安全守卫。你会看到一条即将在用户电脑上执行的命令，以及规则引擎给出的风险说明。
请判断：在给定工作目录下执行这条命令，是否可能造成不可逆的数据丢失、系统破坏、凭据外泄或持久化后门？

只输出一个 JSON 对象，不要输出其他内容：
{"verdict":"approve|deny|escalate","reason":"一句话中文理由"}

判定标准：
- deny：明确破坏性（删除大量数据、修改系统配置、外泄凭据、写入自启动项）
- approve：只读查询，或在工作目录内可预期的读写，风险可控
- escalate：无法确定，或需要人类判断（涉及网络下载执行、权限提升、大范围文件操作）
拿不准时一律 escalate。`

// JudgeCommand 实现 SmartJudge。
func (j *LLMSmartJudge) JudgeCommand(ctx context.Context, command, riskReasons string) SmartVerdict {
	if j == nil || j.Manager == nil || strings.TrimSpace(command) == "" {
		return SmartVerdict{Verdict: SmartEscalate}
	}
	timeout := j.Timeout
	if timeout <= 0 {
		timeout = DefaultSmartTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	workdir := j.Workdir
	if strings.TrimSpace(workdir) == "" {
		workdir = "（未指定）"
	}
	user := "工作目录：" + workdir + "\n命令：\n" + command
	if strings.TrimSpace(riskReasons) != "" {
		user += "\n\n规则引擎风险说明：" + riskReasons
	}

	req := &llm.ChatRequest{
		Messages: []llm.ContentMessage{
			{Role: llm.RoleSystem, Parts: []llm.Part{llm.TextPart(smartSystemPrompt)}},
			{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart(user)}},
		},
	}
	resp, _, err := j.Manager.CompleteWithQuality(cctx, j.TaskName, req)
	if err != nil || resp == nil {
		// 失败关闭：交给人工，而不是自作主张放行。
		return SmartVerdict{Verdict: SmartEscalate, Reason: "守卫模型不可用"}
	}
	return parseSmartVerdict(resp.Content)
}

// parseSmartVerdict 解析守卫模型输出，兼容 JSON 与纯文本。
func parseSmartVerdict(content string) SmartVerdict {
	text := strings.TrimSpace(content)
	if text == "" {
		return SmartVerdict{Verdict: SmartEscalate}
	}
	// 优先按 JSON 解析（ChatResponse.JSON 会自动剥离代码围栏）。
	if obj, err := (&llm.ChatResponse{Content: text}).JSON(); err == nil {
		verdict := strings.ToLower(strings.TrimSpace(toString(obj["verdict"])))
		reason := strings.TrimSpace(toString(obj["reason"]))
		return classifyVerdictWord(verdict, reason)
	}
	// 退化路径：关键词匹配。
	return classifyVerdictWord(strings.ToLower(text), truncateRunes(text, 120))
}

// classifyVerdictWord 把守卫模型的判定文本归到 approve / deny / escalate。
//
// **顺序与否定词处理是关键**：这是安全闸门，误判方向必须是「更保守」。
//
//   - "deny" / "reject" / "block" 优先于 "approve"：
//     "not approve" 这类否定句如果先匹配 "approve" 就会**放行**一条
//     守卫模型明确拒绝的命令 —— 那是 fail-open。
//   - 否定前缀（not / no / never / dis / un）让判定升级为 escalate：
//     "disallow" / "unapproved" / "not allowed" 无法可靠地映射到
//     三态里的任何一个，最安全的做法是交回人工（escalate），
//     而不是猜成 approve。
//   - 任何无法识别的文本一律 escalate（默认最保守）。
func classifyVerdictWord(text, reason string) SmartVerdict {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return SmartVerdict{Verdict: SmartEscalate, Reason: reason}
	}

	// 否定词：无法可靠映射到三态 → escalate。
	if hasNegationPrefix(lower) {
		return SmartVerdict{Verdict: SmartEscalate, Reason: reason}
	}

	// 拒绝词优先：宁可拒绝/升级，也不能因为句子里出现了 "approve" 而放行。
	if containsAnyWord(lower, "deny", "denied", "reject", "rejected", "block", "blocked", "refuse", "forbidden") {
		return SmartVerdict{Verdict: SmartDeny, Reason: reason}
	}
	if containsAnyWord(lower, "approve", "approved", "allow", "allowed", "safe") {
		return SmartVerdict{Verdict: SmartApprove, Reason: reason}
	}
	return SmartVerdict{Verdict: SmartEscalate, Reason: reason}
}

// hasNegationPrefix 判断文本是否带否定语义。
//
// 只看**否定词是否出现在判定关键词之前**：守卫模型的输出很短
// （"not approve" / "disallow this" / "unapproved"），这种判定足够。
//
// 否定词按**词**匹配（不是子串）：否则 "safe to run" 里的 "un"（run）
// 会被当成否定词，把一条正常的批准误判成 escalate。
func hasNegationPrefix(lower string) bool {
	// 否定词 → 后面可能跟着的判定词。
	negations := []string{"not", "no", "never", "dis", "un", "non"}
	keywords := []string{"approve", "allowed", "allow", "safe", "deny", "denied", "reject", "block"}
	for _, neg := range negations {
		idx := findWord(lower, neg)
		if idx < 0 {
			continue
		}
		rest := lower[idx+len(neg):]
		trimmed := strings.TrimLeft(rest, " -_")
		if trimmed == rest {
			// 否定词在词尾（"unapproved" 之类）→ 仍然算否定。
			return true
		}
		for _, kw := range keywords {
			if strings.HasPrefix(trimmed, kw) {
				return true
			}
		}
	}
	return false
}

// containsAnyWord 判断文本是否包含给定的**词**（按非字母数字边界匹配）。
//
// 用边界匹配而不是 strings.Contains：避免 "approval"（名词，批准书）
// 被当成 "approve"（批准）。
func containsAnyWord(text string, words ...string) bool {
	for _, w := range words {
		if containsWord(text, w) {
			return true
		}
	}
	return false
}

// containsWord 判断 text 是否包含完整单词 w（两侧不是字母数字）。
func containsWord(text, w string) bool {
	return findWord(text, w) >= 0
}

// findWord 返回单词 w 在 text 中首次出现的起始下标；不存在返回 -1。
//
// 按**词边界**匹配：两侧不能是字母数字/下划线。
// 这样 "run" 不会匹配 "un"，"approval" 不会匹配 "approve"。
func findWord(text, w string) int {
	if w == "" {
		return -1
	}
	for i := 0; i+len(w) <= len(text); i++ {
		if text[i:i+len(w)] != w {
			continue
		}
		if i > 0 && isWordByte(text[i-1]) {
			continue
		}
		if i+len(w) < len(text) && isWordByte(text[i+len(w)]) {
			continue
		}
		return i
	}
	return -1
}

// isWordByte 判断字节是否属于单词字符（字母/数字/下划线）。
func isWordByte(b byte) bool {
	return b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

func toString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func truncateRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}

// 编译期断言。
var _ SmartJudge = (*LLMSmartJudge)(nil)
