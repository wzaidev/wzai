package maisaka

// 本文件是 Runtime 与 MCP 工具提供方之间的薄适配层。
//
// 为什么需要这一层：Go 侧的 MCP 客户端实现（internal/mcp）本身是完整的，
// 但 Runtime 的工具清单与执行路径原本完全没有接它 —— 模型看不到任何
// MCP 工具（不是「调不通」，是「工具清单里根本没有」）。本文件把
// 「工具清单」与「工具执行」两件事接上，并把**信任闸门**放在执行路径上。
//
// 三条设计约束：
//
//  1. **工具清单只在会话开始时注入一次**。每轮重建工具清单会改变 prompt
//     前缀，直接击穿 prompt 缓存（这是实打实的成本问题）。因此这里对
//     MCP 工具清单做**快照**：会话内固定不变，prompt 前缀稳定。
//
//  2. **MCP 不可用时工具不得出现在清单里**。给模型一个永远调不通的工具
//     比没有这个工具更糟 —— 模型会反复尝试、白白消耗轮次。
//
//  3. **信任闸门必须在调用第三方服务器之前生效**。第三方 MCP 服务器
//     声明的工具可能写文件、发请求、删数据；缺注解不等于安全
//     （fail closed），这一点由 internal/mcp 的 TrustGate 负责。

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/maisaka/tools"
	"github.com/maibot/maibot/internal/mcp"
)

const (
	// mcpSnapshotTimeout 是抓取 MCP 工具清单的超时上限。
	//
	// 只在会话开始（或空快照重试）时触发，正常情况下是一次性的。
	mcpSnapshotTimeout = 10 * time.Second
	// mcpSnapshotRetryInterval 是**空快照**的重试间隔。
	//
	// MCP 服务器可能在会话开始之后才连上；此时若把空清单永久缓存下来，
	// 这个会话就永远看不到 MCP 工具了。有清单之后不再重试 ——
	// 清单稳定正是 prompt 缓存前缀稳定的前提。
	mcpSnapshotRetryInterval = 30 * time.Second
	// mcpApprovalWait 是等待人工授权的最长时间。
	//
	// 工具调用本身通常带着更短的 deadline（模型的一轮思考有上限），
	// 所以实际等待时间取两者的较小值 ✓。
	mcpApprovalWait = 60 * time.Second
	// mcpApprovalSummaryLimit 是送进审批请求的参数摘要长度上限。
	mcpApprovalSummaryLimit = 500
)

// MCPToolSource 是 MCP 工具来源的最小接口。
//
// 生产实现是 *mcp.Provider（见 internal/mcp/provider.go），它满足本接口。
// 这里声明接口而不是直接依赖具体类型，是为了让 Runtime 与 MCP 之间
// 保持一层可替换、可测的薄边界。
type MCPToolSource interface {
	// ListTools 返回全部 MCP 工具的 LLM 定义。
	ListTools(ctx context.Context) []llm.ToolOption
	// ListToolSpecs 返回全部 MCP 工具的统一声明（含安全注解）。
	ListToolSpecs(ctx context.Context) []mcp.ToolSpec
	// Invoke 执行指定 MCP 工具。
	Invoke(ctx context.Context, toolName string, arguments map[string]any) (*mcp.ToolExecutionResult, error)
}

// MCPToolConnectivity 是来源的**可选**连通性探测接口。
//
// 生产实现（*mcp.Provider）实现它：断开的 MCP 服务器上的工具应当从
// 目录里过滤掉、并在被调用时明确回复「暂不可用」。测试桩/不支持该接口
// 的来源按「在线」处理，保持既有快照语义（会话内清单稳定、保 prompt 缓存）。
type MCPToolConnectivity interface {
	// ToolConnected 报告某个可达工具名所属的服务器当前是否在线。
	ToolConnected(toolName string) bool
}

// MCPToolApprover 是 MCP 工具的**人工授权入口**。
//
// 直接复用**命令审批门**（internal/authz.Gate）—— 不另造一套审批通道：
// 操作员已经在 WebUI 的审批页里处理命令审批了，
// MCP 工具的授权走**同一条通道、同一个待办列表、同一份审计** ✓。
//
// 没有它会怎样：信任闸门会 fail closed（缺注解 = 需授权），
// 但**没有任何人能给授权** ⇒ 除只读工具外，所有 MCP 工具都会被永久拒绝
// —— 那是「闸门接上了、门把手没装」。
type MCPToolApprover interface {
	// Submit 提交一条待人工审批的请求，返回请求 ID。
	Submit(req authz.PendingRequest) string
	// Wait 等待该请求的人工决议。
	Wait(ctx context.Context, id string, timeout time.Duration) (authz.Decision, error)
}

// MCPBridge 把 MCP 工具接进 Runtime 的工具面与执行路径。
//
// 每个会话一个实例：它持有本会话的工具清单快照与本会话的授权状态。
type MCPBridge struct {
	source    MCPToolSource
	trust     *mcp.TrustGate
	approval  MCPToolApprover
	sessionID string
	log       *logger.Logger

	mu sync.Mutex
	// options 是工具清单快照（会话内固定，见文件头约束 1）。
	options []llm.ToolOption
	// exposed 是快照里实际暴露的工具名集合（模型能调用的那些）。
	exposed map[string]bool
	// annotations 按工具名保存安全注解，供信任闸门判定。
	annotations map[string]*mcp.ToolAnnotation
	// fetchedAt 是上次抓取快照的时刻。
	fetchedAt time.Time
	// hasSnapshot 表示已经抓取过至少一次。
	hasSnapshot bool
}

// NewMCPBridge 创建 MCP 桥接。
//
// source 为 nil 表示没有可用的 MCP 服务（此时工具面为空、调用直接失败）。
// trust 为 nil 表示信任闸门不可用 —— 此时所有工具调用都会**失败关闭**
// （见 internal/mcp 的 TrustGate.Check 对 nil 闸门的处理）。
func NewMCPBridge(source MCPToolSource, trust *mcp.TrustGate, sessionID string) *MCPBridge {
	return &MCPBridge{
		source:      source,
		trust:       trust,
		sessionID:   sessionID,
		log:         logger.Get("maisaka.mcp"),
		exposed:     map[string]bool{},
		annotations: map[string]*mcp.ToolAnnotation{},
	}
}

// SessionID 返回本桥接绑定的会话 ID。
func (b *MCPBridge) SessionID() string {
	if b == nil {
		return ""
	}
	return b.sessionID
}

// SetApprover 注入人工授权入口。
//
// 生产上注入的是**命令审批门**（internal/authz.Gate）——
// 于是 MCP 工具的授权请求会出现在操作员已经在用的那个待办列表里 ✓。
// 没注入时，破坏性 MCP 工具会被**永久拒绝**（fail closed ✓）。
func (b *MCPBridge) SetApprover(a MCPToolApprover) {
	if b == nil {
		return
	}
	b.approval = a
}

// snapshotLocked 抓取并缓存工具清单快照。
//
// 调用方必须持有 b.mu。
func (b *MCPBridge) snapshotLocked(ctx context.Context) {
	// 已有非空快照 → 固定不变（保 prompt 缓存前缀）。
	// 空快照 → 按间隔重试，给「会话开始后才连上的 MCP 服务器」留机会。
	if b.hasSnapshot {
		if len(b.options) > 0 || time.Since(b.fetchedAt) < mcpSnapshotRetryInterval {
			return
		}
	}
	if b.source == nil {
		b.hasSnapshot = true
		b.fetchedAt = time.Now()
		return
	}

	fetchCtx, cancel := context.WithTimeout(ctx, mcpSnapshotTimeout)
	defer cancel()

	options := b.source.ListTools(fetchCtx)
	specs := b.source.ListToolSpecs(fetchCtx)

	b.options = append([]llm.ToolOption(nil), options...)
	b.exposed = make(map[string]bool, len(b.options))
	for _, opt := range b.options {
		b.exposed[opt.Name] = true
	}
	b.annotations = make(map[string]*mcp.ToolAnnotation, len(specs))
	for i := range specs {
		b.annotations[specs[i].Name] = specs[i].Annotation
	}
	b.hasSnapshot = true
	b.fetchedAt = time.Now()

	if len(b.options) > 0 {
		b.log.Infof("会话 %s 快照 MCP 工具清单：%d 个", b.sessionID, len(b.options))
	}
}

// toolConnected 询问来源该可达名当前是否仍在线。
//
// 来源不支持连通性探测 ⇒ 按在线处理（既有快照语义不变）。
// 注意：调用方若持有 b.mu，这里会进入来源自己的锁；来源不会回调本桥接，
// 锁序是单向的（b.mu → 来源锁），不会形成环。
func (b *MCPBridge) toolConnected(name string) bool {
	if b == nil || b.source == nil {
		return false
	}
	if probe, ok := b.source.(MCPToolConnectivity); ok {
		return probe.ToolConnected(name)
	}
	return true
}

// mcpToolUnavailableMessage 是「工具所属服务器已断开」时回灌给模型的文本。
//
// 要点：明确说「暂不可用」+ 不要重试 + 保留服务器名的级别信息（不给工具名
// 之外的隐私细节）；模型据此换工具或向用户说明，而不是原地重试烧轮次。
func mcpToolUnavailableMessage(name string) string {
	return fmt.Sprintf("工具 %s 暂不可用：所属 MCP 服务器当前未连接。请不要重试该工具；可以改用其他可用工具，或告知用户该 MCP 服务需要重新连接。", name)
}

// ToolOptions 返回快照的 MCP 工具定义（已断开服务器的工具会被过滤掉）。
//
// 返回 nil 表示 MCP 不可用（或没有可用工具）—— 调用方据此**不把它们
// 放进工具清单**，避免给模型一个永远调不通的工具。
func (b *MCPBridge) ToolOptions(ctx context.Context) []llm.ToolOption {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.snapshotLocked(ctx)
	out := make([]llm.ToolOption, 0, len(b.options))
	for _, opt := range b.options {
		// 会话内快照本身保持稳定（保 prompt 缓存），但一台已经断开的
		// 服务器上的工具必须实时过滤掉（否则模型会一直对着死工具撞墙）。
		if b.toolConnected(opt.Name) {
			out = append(out, opt)
		}
	}
	return out
}

// DeferredSpecs 返回快照里的 MCP 工具，作为 deferred 目录项。
//
// MCP 工具**默认不进 prompt**：第三方服务器暴露的工具数量不可控，
// 全部塞进工具定义块会把 prompt 前缀撑大（而且每多一个工具就击穿一次
// 缓存前缀 ✓ —— 工具定义在 prompt 的最前面）。
//
// 它们只作为**可检索目录**暴露：模型用 tool_search 找到，再用 tool_call
// 显式调用 ✓（对齐 Hermes 的做法，见 tools/tool_search.py:150-162：
// MCP 工具默认可延迟）。
func (b *MCPBridge) DeferredSpecs(ctx context.Context) []tools.Spec {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.snapshotLocked(ctx)
	if len(b.options) == 0 {
		return nil
	}
	out := make([]tools.Spec, 0, len(b.options))
	for _, opt := range b.options {
		// 服务器中途断开 ⇒ 它的工具从 deferred 目录里实时过滤掉；
		// 目录同步（syncDeferredCatalog）会在下次构建工具面时移除陈旧条目。
		if !b.toolConnected(opt.Name) {
			continue
		}
		out = append(out, tools.Spec{
			Name:         opt.Name,
			Description:  opt.Description,
			Parameters:   opt.Parameters,
			Stage:        tools.StageAction,
			Visibility:   tools.VisibilityDeferred,
			ProviderName: "mcp",
			ProviderType: "mcp",
		})
	}
	return out
}

// mcpAuthzKeySource 是**可选**接口：MCP 来源能给出"可达名 → 完整名"的映射。
//
// 可选而非写进 MCPToolSource：来源实现可能不止一种（测试桩、未来的别的后端），
// 写进主接口会逼所有实现都补这个方法 ✓ —— 不支持时按原名判定（既有口径）✓。
type mcpAuthzKeySource interface {
	// AuthzKey 返回可达名对应的 authz 判定键（完整名 `<server>__<tool>`）。
	AuthzKey(reachable string) string
}

// AuthzKey 返回工具的 authz 判定键。
//
// MCP 工具的判定键是**完整名**（`<server>__<tool>`）⇒ 与内置工具**分属不同
// 名字空间** ✓ ⇒ 一个叫 `reply` 的 MCP 工具不会继承内置 `reply` 的权限级别 ✓
// （否则就是越权面 ✗ —— 判定按名字走，名字撞了级别就撞了）。
//
// 来源不支持映射时返回原名（未登记 ⇒ 开放，与既有口径一致 ✓）。
func (b *MCPBridge) AuthzKey(name string) string {
	if b == nil || name == "" {
		return name
	}
	if keyed, ok := b.source.(mcpAuthzKeySource); ok {
		if key := keyed.AuthzKey(name); key != "" {
			return key
		}
	}
	return name
}

// IsMCPTool 判断某个工具名是不是本会话暴露的 MCP 工具。
func (b *MCPBridge) IsMCPTool(name string) bool {
	if b == nil || name == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasSnapshot {
		// 尚未抓取快照时先抓一次，让「模型调用了一个清单里没有的工具」
		// 这种情况也能被正确识别。
		b.snapshotLocked(context.Background())
	}
	return b.exposed[name]
}

// AuthorizeTool 是 MCP 工具的**授权入口**。
//
// 会话操作员（或上层授权流程）确认某个 MCP 工具可以在本会话内调用时，
// 调用它给该工具授权；之后本会话内对该工具的调用直通信任闸门。
//
// 授权是**会话级**的：会话结束必须调用 ResetSession 清掉。
func (b *MCPBridge) AuthorizeTool(name string) {
	if b == nil || b.trust == nil {
		return
	}
	b.trust.Authorize(b.sessionID, name)
	b.log.Infof("会话 %s 授权 MCP 工具 %s", b.sessionID, name)
}

// ResetSession 清掉本会话的全部 MCP 工具授权。
//
// 会话结束时必须调用：否则授权会一直有效，会话边界就形同虚设。
func (b *MCPBridge) ResetSession() {
	if b == nil || b.trust == nil {
		return
	}
	b.trust.ResetSession(b.sessionID)
	b.log.Infof("会话 %s 的 MCP 工具授权已清空", b.sessionID)
}

// Execute 执行一个 MCP 工具，并把结果转成回灌给模型的文本。
//
// 顺序很重要：
//  1. **先过信任闸门**，再碰第三方服务器 —— 未授权的破坏性工具连请求
//     都不该发出去；
//  2. 失败**不吞掉**：错误按既有约定（与内置工具一致）转成文本回灌，
//     让模型能据此调整下一步，而不是把失败静默成空结果。
func (b *MCPBridge) Execute(ctx context.Context, name string, args map[string]any) string {
	if b == nil || b.source == nil {
		return fmt.Sprintf("工具 %s 执行失败：MCP 服务不可用。", name)
	}

	// 0. 服务器已经断开（中途断开后快照里可能还留着这项工具）⇒ 明确回复
	// 「暂不可用」并且**绝不请求第三方服务器**（也不弹人工授权卡片：
	// 给一个已经死掉的工具走审批只会白占操作员时间）。
	if !b.toolConnected(name) {
		return mcpToolUnavailableMessage(name)
	}

	// 1. 信任闸门（缺注解 = 不安全 = 需要授权，fail closed）。
	//
	// 没被授权时**不要立刻放弃** —— 先走一次人工授权：
	// 否则非只读 MCP 工具会被永久拒绝（闸门接上了、门把手没装）。
	if err := b.checkTrust(name); err != nil {
		if !b.requestAuthorization(ctx, name, args) {
			return fmt.Sprintf("工具 %s 被拒绝：%v。（如需使用该能力，请让会话操作员在审批页批准后重试。）", name, err)
		}
	}

	// 2. 真正调用第三方 MCP 服务器。
	result, err := b.source.Invoke(ctx, name, args)
	// 调用期间服务器断开（或刚好在读完快照后断开）⇒ 同样给出「暂不可用」，
	// 而不是把底层连接错误原样甩给模型。
	if !b.toolConnected(name) {
		return mcpToolUnavailableMessage(name)
	}
	if err != nil {
		return fmt.Sprintf("工具 %s 执行失败：%v", name, err)
	}
	if result == nil {
		return fmt.Sprintf("工具 %s 执行失败：MCP 服务器没有返回结果。", name)
	}
	if !result.Success {
		detail := result.ErrorMessage
		if detail == "" {
			detail = "未知错误"
		}
		return fmt.Sprintf("工具 %s 执行失败：%s", name, detail)
	}

	// 3. 成功：优先给结构化结果（模型更好读），否则给纯文本。
	if len(result.StructuredContent) > 0 {
		if raw, mErr := json.MarshalIndent(result.StructuredContent, "", "  "); mErr == nil {
			return string(raw)
		}
	}
	return result.Content
}

// checkTrust 走信任闸门判定该工具在当前会话能否直接调用。
func (b *MCPBridge) checkTrust(name string) error {
	b.mu.Lock()
	var annotation *mcp.ToolAnnotation
	if b.hasSnapshot {
		annotation = b.annotations[name]
	}
	b.mu.Unlock()
	// TrustGate.Check 对 nil 闸门同样返回「需要授权」的错误（fail closed）。
	return b.trust.Check(b.sessionID, name, annotation)
}

// requestAuthorization 向操作员请求一次授权。
//
// 返回 true 表示**已获授权**（并已记录为**会话级**授权 ✓），
// false 表示没获授权（超时、被拒，或没有配置授权入口）。
//
// 走的是**命令审批门**那条通道 —— 于是这个请求会出现在操作员已经在用的
// WebUI 审批页里 ✓，不需要学一套新操作。
func (b *MCPBridge) requestAuthorization(ctx context.Context, name string, args map[string]any) bool {
	if b == nil || b.approval == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := b.approval.Submit(authz.PendingRequest{
		Session: b.sessionID,
		Tool:    name,
		Command: mcpAuthorizationSummary(name, args),
		Risk:    "dangerous",
		Reasons: []string{"MCP 工具由第三方服务器提供，需要操作员授权"},
	})
	if id == "" {
		return false
	}
	wait := mcpApprovalWait
	if deadline, ok := ctx.Deadline(); ok {
		if remain := time.Until(deadline); remain < wait {
			wait = remain
		}
	}
	if wait <= 0 {
		return false
	}
	decision, err := b.approval.Wait(ctx, id, wait)
	if err != nil || !decision.Approved {
		b.log.Warnf("会话 %s 的 MCP 工具 %s 未获授权: %v", b.sessionID, name, err)
		return false
	}
	// 授权只对本会话有效（会话结束即失效 ✓）。
	b.AuthorizeTool(name)
	return true
}

// mcpAuthorizationSummary 拼出送进审批请求的可读摘要。
//
// 参数值先过一遍**凭据脱敏**（internal/mcp.RedactSecrets）——
// 审批请求会出现在 WebUI 审批页里，不能把令牌带出去 ✗。
func mcpAuthorizationSummary(name string, args map[string]any) string {
	if len(args) == 0 {
		return "MCP 工具 " + name
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "MCP 工具 " + name
	}
	summary := mcp.RedactSecrets(string(raw))
	if len(summary) > mcpApprovalSummaryLimit {
		summary = summary[:mcpApprovalSummaryLimit] + "…"
	}
	return "MCP 工具 " + name + "，参数：" + summary
}

// mcpBridgeSnapshot 返回当前注入的 MCP 桥接（可能为 nil）。
func (rt *Runtime) mcpBridgeSnapshot() *MCPBridge {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.mcpBridge
}
