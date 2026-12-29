package wzai

// 本文件实现 Runtime 的统一内置工具执行与结果回灌。
//
// 对应 Python：src/maisaka/builtin_tool/__init__.py 的 invoke 逻辑 +
// reasoning_engine 把 tool 结果追加进对话历史的路径。
// 电脑沙盒（internal/computer）的工具在这里桥接，让"帮我干活"真正可用。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/agent"
	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/wzai/tools"
)

// executeBuiltinTool 统一执行一个内置工具，返回面向模型的文本结果。
//
// 这里是**所有工具结果的统一出口**：内置工具、电脑沙盒工具、MCP 工具
// 以及失败/拒绝提示都从这里返回。返回前统一过一道输出截断
// （Hermes 对齐）：超限结果按头尾保留并写明省略量，模型才知道自己
// 拿到的是节选而不是完整输出。
//
// 截断只作用于**回灌给模型**的那一份，原始结果（read_tool_result 读回
// 的那份）不受影响。
//
// 权限检查：每次工具调用都经过 authz.Policy 判定，主体身份取自
// 当前会话最近的入站消息（决定 role）。拒绝时把原因回传给模型，
// 让它向用户解释而不是反复重试。
// 失败不返回 error（工具失败是正常的模型交互，应作为结果回传让模型自适应）。
func (rt *Runtime) executeBuiltinTool(ctx context.Context, name string, args map[string]any) string {
	return TruncateToolOutput(rt.runBuiltinTool(ctx, name, args))
}

// runBuiltinTool 是 executeBuiltinTool 的原始实现（不做输出截断）。
func (rt *Runtime) runBuiltinTool(ctx context.Context, name string, args map[string]any) string {
	// 把会话级模型覆盖与群级沙盒目标绑定到本次工具执行上下文。
	ctx = rt.requestContext(ctx)
	// 0. ⚠️ **回合级打断的安全点 ①**：执行任何工具之前先查一次 ✓ ——
	// 已被打断 ⇒ **立刻停** ⇒ 不再执行任何工具 ✓（模型已经叫停，就不该再动副作用 ✓）。
	// ⚠️ **清位不在这里** ✓ —— 清位由回合收尾负责 ✓（多个工具调用会连续查 ✓ ⇒
	// 若在这里清 ⇒ 第一个工具就把标记清了 ⇒ 后面全都继续跑 ✗✗）。
	if reason, interrupted := rt.interruptReason(); interrupted {
		return fmt.Sprintf("已打断：%s（不再执行任何工具）", reason)
	}

	// 1. 权限判定。
	policy := rt.currentPolicy()
	if policy != nil {
		principal := rt.currentPrincipal()
		if err := policy.Check(principal, name); err != nil {
			return fmt.Sprintf("工具 %s 被拒绝：%v。（如需使用该能力，请让会话操作员执行，或说明你的需求由操作员确认。）", name, err)
		}
	}

	// 2. 电脑沙盒工具桥接：run_command / read_file / write_file / list_dir。
	if result, ok := rt.executeComputerTool(ctx, name, args); ok {
		return result
	}

	// 2.5 外接 Agent 工具桥接：agent_talk / agent_status / agent_chats /
	// agent_recent。
	//
	// ⚠️ 这些工具以前**从来没有进过模型的工具清单** ✗✗ ⇒
	// 外接 Agent 对模型而言完全不存在 ✗（`internal/agent` 的
	// `AgentToolProvider.RegisterTools` 只在测试里被调用 ✓）。
	// ⇒ 现在：清单里暴露（runtime.go ✓）+ 这里能执行 ✓ + app 层注入 ✓。
	if result, ok := rt.executeAgentTool(ctx, name, args); ok {
		return result
	}

	// 3. MCP 工具桥接（第三方 MCP 服务器提供的工具）。
	//
	// 放在电脑工具之后、内置工具之前：MCP 工具名来自第三方，清单里已
	// 与内置工具去重，这里再判一次是为了挡住「模型幻觉出未暴露的 MCP
	// 工具名」这种情况 —— 未暴露的工具一律不碰第三方服务器。
	//
	// 目录里已声明为 builtin/plugin 的同名工具绝不走 MCP 桥接；
	// 这与 InvokeDeferredTool 的快照分流保持一致。
	if providerType, ok := rt.deferredProviderType(name); ok && providerType != "mcp" {
		// 继续走内置 handler；同名冲突由目录快照 fail closed 保证。
	} else if bridge := rt.mcpBridgeSnapshot(); bridge != nil && bridge.IsMCPTool(name) {
		return bridge.Execute(ctx, name, args)
	}

	handler := rt.builtinHandlerCtx(ctx, name)
	if handler == nil {
		return fmt.Sprintf("工具 %s 不存在或未启用。", name)
	}
	inv := tools.Invocation{
		ToolName:  name,
		CallID:    fmt.Sprintf("rt-%d", time.Now().UnixNano()),
		Arguments: args,
	}
	result := handler(inv)
	if !result.Success {
		if result.ErrorMessage != "" {
			return fmt.Sprintf("工具 %s 执行失败：%s", name, result.ErrorMessage)
		}
		return result.Content
	}
	return result.Content
}

// executeComputerTool 桥接电脑沙盒工具；不是电脑工具时返回 ok=false。
func (rt *Runtime) executeComputerTool(ctx context.Context, name string, args map[string]any) (string, bool) {
	rt.mu.RLock()
	computerTools := rt.computerTools
	approver := rt.approver
	rt.mu.RUnlock()
	if computerTools == nil {
		return "", false
	}
	tool, ok := computerTools[name]
	if !ok {
		return "", false
	}
	// 命令内容审批（对应 Hermes 的 approval gate）：authz 只判工具可用性，
	// 这里再判这条命令本身是否安全。write_file/read_file 由沙盒的路径
	// 校验兜底，只有 run_command 需要内容级审批。
	if approver != nil && name == "run_command" {
		command, _ := args["command"].(string)
		if strings.TrimSpace(command) == "" {
			command, _ = args["cmd"].(string)
		}
		decision := approver.ApproveCommand(ctx, rt.opts.SessionID, name, command, "")
		if !decision.Approved {
			return fmt.Sprintf("命令未获批准（%s）：%s", decision.Source, decision.Reason), true
		}
	}
	value, err := tool.Execute(ctx, args)
	if err != nil {
		return fmt.Sprintf("工具 %s 执行失败：%v", name, err), true
	}
	out, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Sprintf("%v", value), true
	}
	return string(out), true
}

// executeAgentTool 桥接外接 Agent 工具；不是 Agent 工具时返回 ok=false。
//
// ⚠️ 这条路径以前**不存在** ✗✗ ⇒ `agent_talk` 等工具即使被模型叫出来，
// 也只会得到「工具不存在或未启用」✗ —— 因为它们根本没进过清单 ✓。
func (rt *Runtime) executeAgentTool(ctx context.Context, name string, args map[string]any) (string, bool) {
	rt.mu.RLock()
	agentTools := rt.agentTools
	rt.mu.RUnlock()
	if agentTools == nil {
		return "", false
	}
	tool, ok := agentTools[name]
	if !ok {
		return "", false
	}
	// 旧版 contracts.Tool 包装需要调用方上下文才能走 rich provider 的白名单/身份判定；
	// 会话身份与平台/用户/群信息来自当前 Runtime 及其最新 principal。
	principal := rt.currentPrincipal()
	platform := rt.opts.Platform
	if principal.Platform != "" {
		platform = principal.Platform
	}
	userID := rt.opts.UserID
	if principal.UserID != "" {
		userID = principal.UserID
	}
	ctx = agent.WithAgentToolContext(ctx, &agent.AgentToolContext{
		SessionID:   rt.opts.SessionID,
		Platform:    platform,
		UserID:      userID,
		GroupID:     rt.opts.GroupID,
		IsGroupChat: rt.opts.IsGroupChat,
	})
	value, err := tool.Execute(ctx, args)
	if err != nil {
		return fmt.Sprintf("工具 %s 执行失败：%v", name, err), true
	}
	out, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Sprintf("%v", value), true
	}
	return string(out), true
}

// builtinHandler 从目录返回工具处理器（带配置开关过滤）。
func (rt *Runtime) builtinHandler(name string) func(tools.Invocation) tools.Result {
	return rt.builtinHandlerCtx(context.Background(), name)
}

// builtinHandlerCtx 与 builtinHandler 相同，但把本次执行的上下文一并交给
// 工具运行时上下文（RunCtx），供需要传播取消的处理器（如同步 subagent）使用。
func (rt *Runtime) builtinHandlerCtx(ctx context.Context, name string) func(tools.Invocation) tools.Result { // 触发器工具优先（它们有自己的简化签名）。
	if handlers := rt.triggerToolsFor(); handlers != nil {
		if fn, ok := handlers[name]; ok {
			return func(inv tools.Invocation) tools.Result {
				text := fn(inv.Arguments)
				return tools.Result{ToolName: name, Success: true, Content: text}
			}
		}
	}
	cfg := tools.CatalogConfig{
		UseNewSendLogic: true,
		PlannerSubagent: rt.subAgentRunner != nil,
		// 后台委派开关：跟着 runtime 的 feature flag 走。
		// 关闭时 subagent_status / subagent_stop 不暴露（没有后台任务可管），
		// 与 Python 的 _is_builtin_tool_enabled_by_config 口径一致。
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
	rctx := rt.BuildToolRuntimeContext()
	if ctx == nil {
		ctx = context.Background()
	}
	rctx.RunCtx = ctx
	handlers := tools.HandlerMap(rctx, cfg)
	return handlers[name]
}

// appendToolResultToHistory 把工具结果放进延迟队列，等下一轮再注入。
//
// 旧实现直接 push 进 chatHistory，会在同一回合内不断增长 prompt、
// 并可能带偏当前对话（还破坏 prompt 缓存）。现在改为：
//   - 本轮只入队（有界 32，丢最旧）；
//   - 下一轮开始时由 Runtime 合并为一条 "[上一轮工具结果]" 系统消息。
//
// 结果本身已经在 executeBuiltinTool 统一出口截断过了，这里不再重复处理。
func (rt *Runtime) appendToolResultToHistory(toolName, result string) {
	rt.queueToolResult(deferredResultHeader, toolName, result)
}

// SetComputerTools 注入电脑沙盒工具表（name -> Tool）。
func (rt *Runtime) SetComputerTools(registry map[string]contracts.Tool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.computerTools = registry
}

// SetAgentTools 注入外接 Agent 工具表（name -> Tool）。
//
// ⚠️ 这条接线点以前**不存在** ✗✗ ⇒ 外接 Agent 的工具对模型完全不可见 ✗。
func (rt *Runtime) SetAgentTools(registry map[string]contracts.Tool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.agentTools = registry
}

// SetAuthzPolicy 注入权限判定器。
func (rt *Runtime) SetAuthzPolicy(policy *authz.Policy) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.authzPolicy = policy
	rt.principal = authz.Principal{
		Role: authz.RoleUser, Platform: rt.opts.Platform, SessionID: rt.opts.SessionID,
		AgentID: rt.opts.AgentID,
	}
}

// SetApprover 注入命令审批门（对应 Hermes 的 approval gate）。
//
// 与 SetAuthzPolicy 互补：Policy 判“能不能用这个工具”，
// Approver 判“这条具体命令是否安全”。nil 表示跳过内容审批。
func (rt *Runtime) SetApprover(a authz.CommandApprover) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.approver = a
}

// SetMCPBridge 注入 MCP 工具桥接。
//
// 注入后本会话的工具清单里会出现 MCP 工具，且模型调用它们时会经过
// 信任闸门（见 mcp_bridge.go）。nil 表示不接入 MCP。
//
// 注意：工具清单是**会话开始时快照一次**的，因此注入应当发生在会话
// 创建时，而不是每轮推理前。
func (rt *Runtime) SetMCPBridge(bridge *MCPBridge) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.mcpBridge = bridge
}

// MCPBridge 返回本会话的 MCP 桥接（可能为 nil）。
func (rt *Runtime) MCPBridge() *MCPBridge {
	return rt.mcpBridgeSnapshot()
}

// currentPolicy 返回权限判定器（可能为 nil）。
func (rt *Runtime) currentPolicy() *authz.Policy {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.authzPolicy
}

// currentPrincipal 返回当前主体身份（锁外使用副本）。
func (rt *Runtime) currentPrincipal() authz.Principal {
	rt.principalMu.RLock()
	defer rt.principalMu.RUnlock()
	return rt.principal
}

// interruptReason 返回当前会话的中断原因；未被打断时第二项为 false。
//
// ⚠️ **只读不写** ✓ —— 中断位的清除由回合收尾负责 ✓
// （工具调用会连续查这个位 ⇒ 若在这里清 ⇒ 第一个工具就把标记清了 ✗✗）。
func (rt *Runtime) interruptReason() (string, bool) {
	sessionID := rt.opts.SessionID
	if sessionID == "" {
		return "", false
	}
	if !IsInterrupted(sessionID) {
		return "", false
	}
	reason := InterruptReason(sessionID)
	if reason == "" {
		reason = "收到中断指令"
	}
	return reason, true
}

// CurrentPrincipal 返回当前主体身份（**副本** ✓）。
//
// 用途：子代理的执行器在 **app 层**装配 ✓ ⇒ 它需要拿到**同一个**身份 ✓
// —— 否则子代理会以「默认身份」执行工具 ⇒ 权限判定形同虚设 ✗。
func (rt *Runtime) CurrentPrincipal() authz.Principal {
	return rt.currentPrincipal()
}

// UpdatePrincipal 在每条入站消息到达时刷新主体身份。
//
// 身份取自消息发送者——工具调用的权限随"谁在说话"变化，
// 这是防止低权限用户借会话执行高权限操作的关键。
func (rt *Runtime) UpdatePrincipal(platform, userID, sessionID string, isLocal bool) {
	rt.UpdatePrincipalForAgent(platform, userID, sessionID, isLocal, rt.opts.AgentID)
}

// UpdatePrincipalForAgent refreshes the speaker identity including the
// control-plane agent scope (operator permissions are agent-scoped).
func (rt *Runtime) UpdatePrincipalForAgent(platform, userID, sessionID string, isLocal bool, agentID uint) {
	rt.principalMu.Lock()
	defer rt.principalMu.Unlock()
	rt.principal = authz.Principal{
		Role:      authz.RoleUser,
		Platform:  platform,
		UserID:    userID,
		SessionID: sessionID,
		AgentID:   agentID,
		IsLocal:   isLocal,
	}
}

// contractsTool 是 contracts.Tool 的别名（本包内引用用）。
type contractsTool = contracts.Tool
