package config

// 本文件对应 MaiBot v1.5.0 src/agent/config.py 的字段约束、默认值、
// 权限策略兼容归一化与校验语义。

import (
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
)

const (
	// AgentSessionScopePerChat 表示按聊天流独立维护外部 ACP 会话。
	AgentSessionScopePerChat = "per_chat"
	// AgentSessionScopeShared 表示全局共享单会话。
	AgentSessionScopeShared = "shared"

	// AgentConnectionDSH 表示 dsh CLI（自动附加 --profile acp）。
	AgentConnectionDSH = "dsh"
	// AgentConnectionDSHDesktop 表示连接运行中的 dsh Desktop 桥接。
	AgentConnectionDSHDesktop = "dsh_desktop"
	// AgentConnectionCustom 表示自定义 ACP 程序。
	AgentConnectionCustom = "custom"

	// PermissionPolicyApprovalRequired 表示除纯只读外均需人工审批。
	PermissionPolicyApprovalRequired = "approval_required"
	// PermissionPolicyAutoAcceptEdits 表示本机工作区内编辑自动放行，其余询问。
	PermissionPolicyAutoAcceptEdits = "auto_accept_edits"
	// PermissionPolicyFullAccess 表示完全访问（默认）。
	PermissionPolicyFullAccess = "full_access"
)

var (
	agentPermissionPolicyAliases = map[string]string{
		"approval_required": PermissionPolicyApprovalRequired,
		"approval-required": PermissionPolicyApprovalRequired,
		"ask":               PermissionPolicyApprovalRequired,
		"auto_accept_edits": PermissionPolicyAutoAcceptEdits,
		"auto-accept-edits": PermissionPolicyAutoAcceptEdits,
		"auto":              PermissionPolicyAutoAcceptEdits,
		"full_access":       PermissionPolicyFullAccess,
		"full-access":       PermissionPolicyFullAccess,
		"always_allow":      PermissionPolicyFullAccess,
		"allow":             PermissionPolicyFullAccess,
	}
	agentPermissionPolicyWarnMu   sync.Mutex
	agentPermissionPolicyWarned   bool
	agentPermissionPolicyWarnOnce = func() {
		agentPermissionPolicyWarnMu.Lock()
		defer agentPermissionPolicyWarnMu.Unlock()
		if agentPermissionPolicyWarned {
			return
		}
		agentPermissionPolicyWarned = true
		logger.Get("config.agent").Warnf(
			"acp_permission_policy='auto' 已废弃并收敛为纯客户端 'auto_accept_edits'；" +
				"如需切换外部 Agent 原生模式请在 WebUI 会话控制栏手动操作")
	}
)

// NormalizeAgentPermissionPolicy 按 Python 版 normalize_permission_policy 语义
// 归一化权限策略别名（trim + 小写）。
//
// 未知值 / 空字符串原样返回，由后续校验拒绝；因此显式写错不会被静默改为
// 默认的 full_access。
func NormalizeAgentPermissionPolicy(value string) string {
	cleaned := strings.ToLower(strings.TrimSpace(value))
	canonical, ok := agentPermissionPolicyAliases[cleaned]
	if !ok {
		return value
	}
	if cleaned == "auto" {
		agentPermissionPolicyWarnOnce()
	}
	return canonical
}

// NormalizeAgentConfig 为程序化构造的配置补齐默认值、映射旧版简化 Agent 字段
// 并归一化权限策略别名。
//
// 注意：调用方若需要区分「显式非法值」，应在归一化前调用 Validate；配置文件
// 加载路径使用更严格的 normalizeAgentConfigLoaded + Validate，不会把显式越界值
// 悄悄改成默认值。
func NormalizeAgentConfig(cfg AgentConfig) AgentConfig {
	defaults := DefaultAgentConfig()

	// 旧版兼容字段仅在对应新字段为空时回退。
	if strings.TrimSpace(cfg.ACPCommand) == "" {
		if strings.TrimSpace(cfg.Command) != "" {
			cfg.ACPCommand = cfg.Command
		} else {
			cfg.ACPCommand = defaults.ACPCommand
		}
	}
	if len(cfg.ACPArgs) == 0 && len(cfg.Args) > 0 {
		cfg.ACPArgs = append([]string(nil), cfg.Args...)
	}
	if cfg.ACPCwd == "" && cfg.WorkDir != "" {
		cfg.ACPCwd = cfg.WorkDir
	}
	if len(cfg.ACPEnv) == 0 && len(cfg.Env) > 0 {
		cfg.ACPEnv = cloneStringMap(cfg.Env)
	}
	if cfg.ACPTimeout == 0 {
		if cfg.TimeoutSeconds > 0 {
			cfg.ACPTimeout = cfg.TimeoutSeconds
		} else {
			cfg.ACPTimeout = defaults.ACPTimeout
		}
	}
	if cfg.SessionScope == "" {
		cfg.SessionScope = defaults.SessionScope
	}
	if cfg.Connection == "" {
		cfg.Connection = defaults.Connection
	}
	if cfg.MaxChatSessions == 0 {
		cfg.MaxChatSessions = defaults.MaxChatSessions
	}
	if cfg.MaxConcurrentTurns == 0 {
		cfg.MaxConcurrentTurns = defaults.MaxConcurrentTurns
	}
	if cfg.ACPPermissionPolicy == "" {
		cfg.ACPPermissionPolicy = defaults.ACPPermissionPolicy
	}
	cfg.ACPPermissionPolicy = NormalizeAgentPermissionPolicy(cfg.ACPPermissionPolicy)

	if cfg.AllowUsers == nil {
		cfg.AllowUsers = []string{}
	}
	if cfg.AllowGroups == nil {
		cfg.AllowGroups = []string{}
	}
	if cfg.PlannerSessions == nil {
		cfg.PlannerSessions = []string{}
	}
	if cfg.ACPArgs == nil {
		cfg.ACPArgs = []string{}
	}
	if cfg.ACPEnv == nil {
		cfg.ACPEnv = map[string]string{}
	}
	return cfg
}

// normalizeAgentConfigLoaded 是配置文件加载路径的归一化：只做权限策略别名
// 归一化与缺失集合类型补空，不覆盖显式写出的非法值（留给 Validate 报错）。
func normalizeAgentConfigLoaded(cfg AgentConfig) AgentConfig {
	defaults := DefaultAgentConfig()
	// 旧版配置兼容：仅在对应新字段为空 / 仍为默认值时回退。
	if cfg.ACPCommand == defaults.ACPCommand && strings.TrimSpace(cfg.Command) != "" {
		cfg.ACPCommand = cfg.Command
	}
	if cfg.ACPCwd == "" && cfg.WorkDir != "" {
		cfg.ACPCwd = cfg.WorkDir
	}
	if len(cfg.ACPArgs) == 0 && len(cfg.Args) > 0 {
		cfg.ACPArgs = append([]string(nil), cfg.Args...)
	}
	if len(cfg.ACPEnv) == 0 && len(cfg.Env) > 0 {
		cfg.ACPEnv = cloneStringMap(cfg.Env)
	}
	cfg.ACPPermissionPolicy = NormalizeAgentPermissionPolicy(cfg.ACPPermissionPolicy)
	if cfg.AllowUsers == nil {
		cfg.AllowUsers = []string{}
	}
	if cfg.AllowGroups == nil {
		cfg.AllowGroups = []string{}
	}
	if cfg.PlannerSessions == nil {
		cfg.PlannerSessions = []string{}
	}
	if cfg.ACPArgs == nil {
		cfg.ACPArgs = []string{}
	}
	if cfg.ACPEnv == nil {
		cfg.ACPEnv = map[string]string{}
	}
	return cfg
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Validate 按 Python 版 pydantic 字段约束校验 AgentConfig。
//
// 注意：权限策略别名需先经 NormalizeAgentConfig / normalizeAgentConfigLoaded
// 归一化，这里只接受三个规范值。
func (c AgentConfig) Validate() error {
	switch c.SessionScope {
	case AgentSessionScopePerChat, AgentSessionScopeShared:
	default:
		return fmt.Errorf("配置校验失败: agent.session_scope 取值非法: %q（应为 per_chat/shared）", c.SessionScope)
	}
	if c.MaxChatSessions < 1 || c.MaxChatSessions > 64 {
		return fmt.Errorf("配置校验失败: agent.max_chat_sessions 超出范围 [1,64]: %d", c.MaxChatSessions)
	}
	if c.MaxConcurrentTurns < 1 || c.MaxConcurrentTurns > 16 {
		return fmt.Errorf("配置校验失败: agent.max_concurrent_turns 超出范围 [1,16]: %d", c.MaxConcurrentTurns)
	}
	switch c.Connection {
	case AgentConnectionDSH, AgentConnectionDSHDesktop, AgentConnectionCustom:
	default:
		return fmt.Errorf("配置校验失败: agent.connection 取值非法: %q（应为 dsh/dsh_desktop/custom）", c.Connection)
	}
	if c.MCPPort < 0 || c.MCPPort > 65535 {
		return fmt.Errorf("配置校验失败: agent.mcp_port 超出范围 [0,65535]: %d", c.MCPPort)
	}
	if math.IsNaN(c.ACPTimeout) || math.IsInf(c.ACPTimeout, 0) || c.ACPTimeout <= 0 {
		return fmt.Errorf("配置校验失败: agent.acp_timeout 必须为大于 0 的有限数值: %v", c.ACPTimeout)
	}
	if math.IsNaN(c.ACPTurnTimeout) || math.IsInf(c.ACPTurnTimeout, 0) || c.ACPTurnTimeout < 0 {
		return fmt.Errorf("配置校验失败: agent.acp_turn_timeout 必须为大于等于 0 的有限数值: %v", c.ACPTurnTimeout)
	}
	if math.IsNaN(c.ACPIdleTimeout) || math.IsInf(c.ACPIdleTimeout, 0) || c.ACPIdleTimeout < 0 {
		return fmt.Errorf("配置校验失败: agent.acp_idle_timeout 必须为大于等于 0 的有限数值: %v", c.ACPIdleTimeout)
	}
	if math.IsNaN(c.ACPApprovalTimeout) || math.IsInf(c.ACPApprovalTimeout, 0) || c.ACPApprovalTimeout < 0 {
		return fmt.Errorf("配置校验失败: agent.acp_approval_timeout 必须为大于等于 0 的有限数值: %v", c.ACPApprovalTimeout)
	}
	switch c.ACPPermissionPolicy {
	case PermissionPolicyApprovalRequired, PermissionPolicyAutoAcceptEdits, PermissionPolicyFullAccess:
	default:
		return fmt.Errorf("配置校验失败: agent.acp_permission_policy 取值非法: %q"+
			"（应为 approval_required/auto_accept_edits/full_access）", c.ACPPermissionPolicy)
	}
	return nil
}
